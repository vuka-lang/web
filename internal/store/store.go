// Package store is the host engine's state seam (vuka-lang/web#226): one
// small keyed store under everything the engine keeps for an app beyond a
// request — the visitors' sessions and sign-ins, users' versions and
// revocations, opaque tokens, the login throttle's counts, the crons'
// tick claims — with three backends:
//
//   - memory: a map in the engine's process. Lost when the engine exits,
//     not shared between engines: what the engine kept before the seam.
//   - redis: a Redis server (the [server] relay's URL, internal/redis).
//     Survives an engine's restart; every engine on the server shares it.
//   - db: a table of the app's database (the [db] the engine opens for its
//     reads), SQLite, PostgreSQL or MySQL. Survives a restart; every engine
//     on the database shares it.
//
// The contract every backend keeps — the one future consumers build on:
//
//   - A key is a string of at most MaxKey bytes; a value is bytes, never
//     interpreted. Keys of one store share one namespace: a lease is a key
//     whose value is its holder.
//   - A ttl of 0 or less keeps a value until it is deleted; a positive ttl
//     ends it once it passes (to the millisecond). An ended value reads as
//     absent, everywhere at once.
//   - Get, Set and Delete are single-key and atomic. CompareAndSwap is the
//     one read-modify-write: it writes only when the key still holds what
//     the caller read (nil: holds nothing), so concurrent writers on any
//     number of engines lose cleanly and retry — no lost update.
//   - Incr is the one atomic counter: one more on every call, counting
//     from 1 for a key holding nothing, whose ttl is set then and left
//     alone after — a fixed window ends when it ends. Writers on any
//     number of engines count together, none lost.
//   - Acquire, Renew and Release are leases: a key held by one holder until
//     its ttl passes or the holder releases it. Acquire by the holder
//     itself renews; Renew and Release by another holder change nothing.
//   - Errors are the backend's (a connection, a query): a caller decides
//     whether to fail its request or carry on without the store.
//   - Watch is optional (Watcher): the memory store tells of a key's next
//     change, release or expiry; a shared backend's caller polls instead.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"
)

// MaxKey is the longest key a store takes, in bytes: a caller with longer
// ones hashes them (Key).
const MaxKey = 250

// Store is the engine's keyed state.
type Store interface {
	// Get is key's value; ok false when it holds none (or it ended).
	Get(ctx context.Context, key string) (val []byte, ok bool, err error)
	// Set keeps val under key for ttl (0: until deleted).
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	// CompareAndSwap keeps val under key for ttl when key holds old —
	// when old is nil, when it holds nothing — reporting whether it did.
	CompareAndSwap(ctx context.Context, key string, old, val []byte, ttl time.Duration) (bool, error)
	// Delete removes key's value; nothing when there is none.
	Delete(ctx context.Context, key string) error

	// Incr adds one to the counter key holds, atomically, and returns the
	// count: a key holding nothing (or whose value ended) counts from 1,
	// kept for ttl from then — later increments leave the ttl as it is, so
	// a counter's window ends when it ends (rate limits, vuka-lang/web#229).
	// A counter is its own kind of key, read only through Incr: don't
	// Get, Set or swap it (backends keep the count differently).
	Incr(ctx context.Context, key string, ttl time.Duration) (int64, error)

	// Acquire takes the lease key for holder for ttl unless another holder
	// has it: whether holder has it now (its own lease renewed).
	Acquire(ctx context.Context, key, holder string, ttl time.Duration) (bool, error)
	// Renew extends holder's lease key to ttl from now: false when holder
	// doesn't hold it (released, ended, another's).
	Renew(ctx context.Context, key, holder string, ttl time.Duration) (bool, error)
	// Release ends holder's lease key: false when holder didn't hold it.
	Release(ctx context.Context, key, holder string) (bool, error)

	// Shared reports whether the store outlives the engine and other
	// engines see it: false for memory.
	Shared() bool
	// Close releases the backend's connections (a db store's pool stays
	// open when it isn't the store's own).
	Close() error
}

// Watcher is a store that tells of changes: the channel closes at key's
// next set, delete, swap, release or expiry; stop forgets it.
type Watcher interface {
	Watch(key string) (changed <-chan struct{}, stop func())
}

// Backends' names, as [server] store takes them.
const (
	Memory = "memory"
	Redis  = "redis"
	DB     = "db"
)

// ErrKey is a key that is empty or longer than MaxKey.
var ErrKey = errors.New("store: a key is 1 to 250 bytes")

func checkKey(key string) error {
	if key == "" || len(key) > MaxKey {
		return fmt.Errorf("%w (%d)", ErrKey, len(key))
	}
	return nil
}

// Key is prefix+s, or — when that is longer than MaxKey — prefix, "#"
// and the SHA-256 of s: a key for any s (a login, an address).
func Key(prefix, s string) string {
	if len(prefix)+len(s) <= MaxKey {
		return prefix + s
	}
	sum := sha256.Sum256([]byte(s))
	return prefix + "#" + hex.EncodeToString(sum[:])
}

// errLeaseTTL is a lease asked for without a positive ttl.
var errLeaseTTL = errors.New("store: a lease's ttl is positive")

// Update is the read-modify-write every consumer's write is: fn gets key's
// value (nil: none) and returns the new one and its ttl — nil to leave it
// as it is — retried on another writer's swap until it lands or tries run
// out. It returns what was written (or kept).
func Update(ctx context.Context, s Store, key string, fn func(old []byte) (val []byte, ttl time.Duration, err error)) ([]byte, error) {
	for try := range updateTries {
		old, ok, err := s.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if !ok {
			old = nil
		}
		val, ttl, err := fn(old)
		if err != nil || val == nil {
			return old, err
		}
		done, err := s.CompareAndSwap(ctx, key, old, val, ttl)
		if err != nil {
			return nil, err
		}
		if done {
			return val, nil
		}
		// another writer landed first: back off a little, jittered, so
		// writers on many engines don't keep colliding
		t := time.NewTimer(time.Duration(rand.Int64N(int64(min(try+1, 20)) * int64(time.Millisecond))))
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("store: %d writers raced on one key; giving up", updateTries)
}

// updateTries bounds Update's retries: writers of one key contending that
// long are a bug, not load.
const updateTries = 64
