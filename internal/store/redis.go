package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/web/v2/internal/redis"
)

// RedisStore is the redis backend: every key under the store's prefix, on
// a few connections. Its commands are Redis's oldest — GET, SET (NX, PX),
// DEL, INCR and PEXPIRE for the counters, and WATCH/MULTI/EXEC for the
// swaps — so any server or compatible service takes them; no script runs
// on the server.
type RedisStore struct {
	prefix string
	conns  []*redis.Client
	next   atomic.Uint32
}

// redisConns is how many connections a redis store keeps: a swap holds one
// for its WATCH … EXEC, the others serve meanwhile.
const redisConns = 4

// DialRedis connects to the server at rawURL (redis://, rediss://): the
// store's keys begin with prefix.
func DialRedis(ctx context.Context, rawURL, prefix string) (*RedisStore, error) {
	o, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, err
	}
	s := &RedisStore{prefix: prefix}
	for range redisConns {
		cl, err := redis.Dial(ctx, o)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("connecting to %s: %w", redis.Redact(rawURL), err)
		}
		s.conns = append(s.conns, cl)
	}
	return s, nil
}

// NewRedis is a store on connections already dialled (the relay's).
func NewRedis(prefix string, conns ...*redis.Client) *RedisStore {
	return &RedisStore{prefix: prefix, conns: conns}
}

func (s *RedisStore) Shared() bool { return true }

func (s *RedisStore) Close() error {
	var errs []error
	for _, c := range s.conns {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

func (s *RedisStore) conn() *redis.Client {
	return s.conns[int(s.next.Add(1))%len(s.conns)]
}

func px(ttl time.Duration) string {
	return strconv.FormatInt(max(ttl.Milliseconds(), 1), 10)
}

func (s *RedisStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := checkKey(key); err != nil {
		return nil, false, err
	}
	r, err := s.conn().Do(ctx, "GET", s.prefix+key)
	return bulk(r, err)
}

func bulk(r any, err error) ([]byte, bool, error) {
	if err != nil {
		return nil, false, err
	}
	switch r := r.(type) {
	case nil:
		return nil, false, nil
	case []byte:
		if r == nil {
			r = []byte{}
		}
		return r, true, nil
	}
	return nil, false, fmt.Errorf("store: GET answered %T", r)
}

func (s *RedisStore) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := checkKey(key); err != nil {
		return err
	}
	args := []string{"SET", s.prefix + key, string(val)}
	if ttl > 0 {
		args = append(args, "PX", px(ttl))
	}
	_, err := s.conn().Do(ctx, args...)
	return err
}

// Incr is INCR, and — for a fresh counter — PEXPIRE: both commands any
// Redis-compatible server takes. The window's index rides the key, so a
// counter whose PEXPIRE was lost (a connection cut between the two) is
// never read again, only left for the server's memory until it is swept.
func (s *RedisStore) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if err := checkKey(key); err != nil {
		return 0, err
	}
	c := s.conn()
	r, err := c.Do(ctx, "INCR", s.prefix+key)
	if err != nil {
		return 0, err
	}
	n, ok := r.(int64)
	if !ok {
		return 0, fmt.Errorf("store: INCR answered %T", r)
	}
	if n == 1 && ttl > 0 {
		if _, err := c.Do(ctx, "PEXPIRE", s.prefix+key, px(ttl)); err != nil {
			return 0, err
		}
	}
	return n, nil
}

func (s *RedisStore) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	_, err := s.conn().Do(ctx, "DEL", s.prefix+key)
	return err
}

func (s *RedisStore) CompareAndSwap(ctx context.Context, key string, old, val []byte, ttl time.Duration) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	k := s.prefix + key
	if old == nil { // nothing there: SET NX is the swap
		args := []string{"SET", k, string(val), "NX"}
		if ttl > 0 {
			args = append(args, "PX", px(ttl))
		}
		r, err := s.conn().Do(ctx, args...)
		return r == "OK", err
	}
	set := []string{"SET", k, string(val)}
	if ttl > 0 {
		set = append(set, "PX", px(ttl))
	}
	return s.watched(ctx, k, old, set)
}

// watched runs cmd in a transaction when k holds want: WATCH k, GET k,
// MULTI, cmd, EXEC — whether it ran (EXEC aborts when k changed between).
func (s *RedisStore) watched(ctx context.Context, k string, want []byte, cmd []string) (bool, error) {
	var done bool
	err := s.conn().Tx(ctx, func(do func(args ...string) (any, error)) error {
		if _, err := do("WATCH", k); err != nil {
			return err
		}
		cur, ok, err := bulk(do("GET", k))
		if err != nil {
			do("UNWATCH")
			return err
		}
		if !ok || !bytes.Equal(cur, want) {
			_, err := do("UNWATCH")
			return err
		}
		if _, err := do("MULTI"); err != nil {
			do("DISCARD")
			return err
		}
		if _, err := do(cmd...); err != nil {
			do("DISCARD")
			return err
		}
		r, err := do("EXEC")
		if err != nil {
			return err
		}
		done = r != nil // a nil reply: the watched key changed, nothing ran
		return nil
	})
	return done, err
}

func (s *RedisStore) Acquire(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	ok, err := s.CompareAndSwap(ctx, key, nil, []byte(holder), ttl)
	if ok || err != nil {
		return ok, err
	}
	return s.Renew(ctx, key, holder, ttl) // its own lease
}

func (s *RedisStore) Renew(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	return s.CompareAndSwap(ctx, key, []byte(holder), []byte(holder), ttl)
}

func (s *RedisStore) Release(ctx context.Context, key, holder string) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	k := s.prefix + key
	return s.watched(ctx, k, []byte(holder), []string{"DEL", k})
}
