// Package loginthrottle is the login throttle web's auth module and the
// host engine share: failed logins counted per login, per account and per
// client address within a window, further attempts refused until the
// oldest failure is a window old.
package loginthrottle

import (
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// Limits are a throttle's counts and window (auth.Throttle).
type Limits struct {
	PerLogin int
	PerIP    int
	Window   time.Duration
}

// maxThrottleKeys bounds the logins, accounts and addresses counted at
// once: past it, the one whose last failure is oldest is forgotten.
const maxThrottleKeys = 100_000

// maxLoginKey bounds a login's key, in bytes.
const maxLoginKey = 256

// Throttler counts failed logins. Mu guards Fails and Max, which tests
// read and bound.
type Throttler struct {
	cfg   Limits
	Mu    sync.Mutex
	Fails map[string][]time.Time // "login:x" / "user:id" / "ip:y" → failure times, oldest first
	ops   int
	Max   int // the keys counted at once
}

// New is a throttler with no failures counted.
func New(cfg Limits) *Throttler {
	return &Throttler{cfg: cfg, Fails: map[string][]time.Time{}, Max: maxThrottleKeys}
}

// foldLogin is how logins compare: compatibility forms joined (NFKC), case
// folded, accents dropped — as a database collation that is case- and
// accent-insensitive finds the same row for "Admin", "ADMIN" and "ádmin",
// they count as one login.
var foldLogin = sync.Pool{New: func() any {
	return transform.Chain(norm.NFKC, cases.Fold(), norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
}}

// LoginKey is the key a login counts under: folded (foldLogin).
func LoginKey(login string) string {
	login = strings.TrimSpace(login)
	if len(login) > 4*maxLoginKey {
		login = login[:4*maxLoginKey]
	}
	t := foldLogin.Get().(transform.Transformer)
	folded, _, err := transform.String(t, login)
	foldLogin.Put(t)
	if err != nil {
		folded = strings.ToLower(login)
	}
	if len(folded) > maxLoginKey {
		folded = folded[:maxLoginKey]
		for !utf8.ValidString(folded) {
			folded = folded[:len(folded)-1]
		}
	}
	return "login:" + folded
}

func userKey(uid string) string {
	if len(uid) > maxLoginKey {
		uid = uid[:maxLoginKey]
	}
	return "user:" + uid
}

// Wait is how long attempts for login from ip must wait; 0 when they may
// go ahead.
func (t *Throttler) Wait(login, ip string, now time.Time) time.Duration {
	t.Mu.Lock()
	defer t.Mu.Unlock()
	return max(t.waitFor(LoginKey(login), t.cfg.PerLogin, now), t.waitFor("ip:"+ip, t.cfg.PerIP, now))
}

// WaitUser is how long attempts at the account uid must wait, whatever
// login found it.
func (t *Throttler) WaitUser(uid string, now time.Time) time.Duration {
	t.Mu.Lock()
	defer t.Mu.Unlock()
	return t.waitFor(userKey(uid), t.cfg.PerLogin, now)
}

func (t *Throttler) waitFor(key string, limit int, now time.Time) time.Duration {
	if limit <= 0 {
		return 0
	}
	fs := t.recent(key, now)
	if len(fs) < limit {
		return 0
	}
	return fs[len(fs)-limit].Add(t.cfg.Window).Sub(now)
}

// recent drops key's failures older than the window.
func (t *Throttler) recent(key string, now time.Time) []time.Time {
	fs := t.Fails[key]
	i := 0
	for i < len(fs) && now.Sub(fs[i]) >= t.cfg.Window {
		i++
	}
	if fs = fs[i:]; len(fs) == 0 {
		delete(t.Fails, key)
	} else {
		t.Fails[key] = fs
	}
	return fs
}

// Fail counts a failed attempt for login from ip, and for the account uid
// when the login found one.
func (t *Throttler) Fail(login, ip, uid string, now time.Time) {
	t.Mu.Lock()
	defer t.Mu.Unlock()
	keys := []string{LoginKey(login), "ip:" + ip}
	if uid != "" {
		keys = append(keys, userKey(uid))
	}
	for _, k := range keys {
		fs := t.recent(k, now)
		if len(fs) == 0 && len(t.Fails) >= t.Max {
			t.evict(now)
		}
		if len(fs) >= 1000 {
			fs = fs[1:]
		}
		t.Fails[k] = append(fs, now)
	}
	if t.ops++; t.ops%1000 == 0 {
		for k := range t.Fails {
			t.recent(k, now)
		}
	}
}

// evict makes room for a key: the expired go, then, if that isn't
// enough, the key whose last failure is oldest.
func (t *Throttler) evict(now time.Time) {
	for k := range t.Fails {
		t.recent(k, now)
	}
	if len(t.Fails) < t.Max {
		return
	}
	var oldest string
	var at time.Time
	for k, fs := range t.Fails {
		if last := fs[len(fs)-1]; oldest == "" || last.Before(at) {
			oldest, at = k, last
		}
	}
	delete(t.Fails, oldest)
}

// Succeed forgets a login's and its account's failures once it signs in.
func (t *Throttler) Succeed(login, uid string) {
	t.Mu.Lock()
	defer t.Mu.Unlock()
	delete(t.Fails, LoginKey(login))
	delete(t.Fails, userKey(uid))
}
