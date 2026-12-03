package hostengine

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/vuka-lang/web/v2/internal/loginthrottle"
	"github.com/vuka-lang/web/v2/internal/store"
)

// The login throttle on a shared store (#226): the counts web's auth keeps
// in its process (internal/loginthrottle) kept on the store instead —
// per login, per account and per client address, each a key holding its
// failures' times within the window — so a password guessed on every
// engine counts once, and survives a restart. The memory store keeps the
// process's throttler, bounded as Go's.

// loginThrottle is what identity counts failed logins with:
// *loginthrottle.Throttler, or storeThrottle.
type loginThrottle interface {
	Wait(login, ip string, now time.Time) time.Duration
	WaitUser(uid string, now time.Time) time.Duration
	Fail(login, ip, uid string, now time.Time)
	Succeed(login, uid string)
}

type storeThrottle struct {
	st  store.Store
	cfg loginthrottle.Limits
}

func throttleKeys(login, ip string) (string, string) {
	return store.Key("l:", loginthrottle.LoginKey(login)), store.Key("l:", "ip:"+ip)
}

func throttleUser(uid string) string { return store.Key("l:", "user:"+uid) }

func (t storeThrottle) Wait(login, ip string, now time.Time) time.Duration {
	lk, ik := throttleKeys(login, ip)
	return max(t.waitFor(lk, t.cfg.PerLogin, now), t.waitFor(ik, t.cfg.PerIP, now))
}

func (t storeThrottle) WaitUser(uid string, now time.Time) time.Duration {
	return t.waitFor(throttleUser(uid), t.cfg.PerLogin, now)
}

// waitFor is loginthrottle's: once limit failures fall in the window, the
// wait until the oldest of them leaves it. A store that fails is logged
// and lets the attempt go ahead.
func (t storeThrottle) waitFor(key string, limit int, now time.Time) time.Duration {
	if limit <= 0 {
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	b, ok, err := t.st.Get(ctx, key)
	if err != nil {
		log.Printf("hostengine: reading the login throttle from the store: %v", err)
		return 0
	}
	if !ok {
		return 0
	}
	fs := t.recent(b, now)
	if len(fs) < limit {
		return 0
	}
	return time.UnixMilli(fs[len(fs)-limit]).Add(t.cfg.Window).Sub(now)
}

// recent is a key's failures within the window, oldest first.
func (t storeThrottle) recent(b []byte, now time.Time) []int64 {
	var fs []int64
	json.Unmarshal(b, &fs)
	from := now.Add(-t.cfg.Window).UnixMilli()
	i := 0
	for i < len(fs) && fs[i] <= from {
		i++
	}
	return fs[i:]
}

func (t storeThrottle) Fail(login, ip, uid string, now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	lk, ik := throttleKeys(login, ip)
	keys := []string{lk, ik}
	if uid != "" {
		keys = append(keys, throttleUser(uid))
	}
	for _, k := range keys {
		_, err := store.Update(ctx, t.st, k, func(old []byte) ([]byte, time.Duration, error) {
			fs := t.recent(old, now)
			if len(fs) >= 1000 {
				fs = fs[1:]
			}
			b, err := json.Marshal(append(fs, now.UnixMilli()))
			return b, t.cfg.Window, err
		})
		if err != nil {
			log.Printf("hostengine: counting a failed login on the store: %v", err)
		}
	}
}

func (t storeThrottle) Succeed(login, uid string) {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	lk, _ := throttleKeys(login, "")
	for _, k := range []string{lk, throttleUser(uid)} {
		if err := t.st.Delete(ctx, k); err != nil {
			log.Printf("hostengine: forgetting a login's failures on the store: %v", err)
		}
	}
}
