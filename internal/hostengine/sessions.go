package hostengine

import (
	"context"
	"encoding/json"
	"log"
	"maps"
	"net/http"
	"time"

	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/store"
)

// The visitors' sessions on the engine's store (#226, internal/store): one
// key per session, "s:" and its key (the cookie secret's SHA-256), holding
// its values, who it is signed in as and that user's sign-in epoch then
// (users.go), and when it ends. With the memory store a session lives in
// the engine's memory, as before; with a shared store (redis, db) it
// survives the engine's restart and every engine serving the app reads
// it, so a visitor needs no affinity to one engine.
//
// A session's key outlives its end by sessionGrace, so that a visitor
// coming back with the cookie of an ended session is told (ended: a new
// cookie), as the memory map told before; past that the cookie has
// expired in the browser too.

const sessionGrace = 24 * time.Hour

// visits is the sessions' store.
type visits struct {
	st    store.Store
	users *userRecs
}

// session is a session as the store keeps it.
type session struct {
	Values  map[string]any `json:"v,omitempty"`
	User    string         `json:"u,omitempty"` // who it is signed in as; "" for no one
	Epoch   uint64         `json:"e,omitempty"` // the user's sign-in epoch at sign-in
	Expires int64          `json:"x"`           // Unix ms
}

func (s *session) ended(now time.Time) bool { return now.UnixMilli() >= s.Expires }

// newVisits is sessions in a memory store of their own.
func newVisits() *visits { return newVisitsOn(store.NewMemory(nil)) }

// newVisitsOn is sessions in st.
func newVisitsOn(st store.Store) *visits { return &visits{st: st, users: newUserRecs(st)} }

func sessionKey(key string) string { return store.Key("s:", key) }

// get is key's session; nil when it has none, ended reporting one that
// ended.
func (s *visits) get(ctx context.Context, key string) (v *session, ended bool, err error) {
	b, ok, err := s.st.Get(ctx, sessionKey(key))
	if err != nil || !ok {
		return nil, false, err
	}
	v = &session{}
	if err := json.Unmarshal(b, v); err != nil {
		return nil, false, err
	}
	if v.ended(time.Now()) {
		return nil, true, nil
	}
	return v, false, nil
}

// values is a copy of the values of the session under key: an empty map
// for none, or one that ended.
func (s *visits) values(ctx context.Context, key string) (map[string]any, error) {
	v, _, err := s.get(ctx, key)
	if err != nil || v == nil || v.Values == nil {
		return map[string]any{}, err
	}
	return v.Values, nil
}

// ended reports whether key's session ended.
func (s *visits) ended(ctx context.Context, key string) (bool, error) {
	_, ended, err := s.get(ctx, key)
	return ended, err
}

// update rewrites key's session with fn, which gets it (nil: none, or
// ended) and returns it changed — nil to write nothing.
func (s *visits) update(ctx context.Context, key string, fn func(v *session) *session) error {
	_, err := store.Update(ctx, s.st, sessionKey(key), func(old []byte) ([]byte, time.Duration, error) {
		var v *session
		if old != nil {
			v = &session{}
			if err := json.Unmarshal(old, v); err != nil || v.ended(time.Now()) {
				v = nil
			}
		}
		if v = fn(v); v == nil {
			return nil, 0, nil
		}
		ttl := time.Until(time.UnixMilli(v.Expires)) + sessionGrace
		if ttl <= 0 {
			return nil, 0, nil
		}
		b, err := json.Marshal(v)
		return b, ttl, err
	})
	return err
}

// apply sets and deletes values of key's session, making it (to last
// ttl) when it has none.
func (s *visits) apply(ctx context.Context, key string, set map[string]any, del []string, ttl time.Duration) error {
	return s.update(ctx, key, func(v *session) *session {
		if v == nil {
			if len(set) == 0 {
				return nil
			}
			v = &session{Expires: time.Now().Add(ttl).UnixMilli()}
		}
		if v.Values == nil {
			v.Values = map[string]any{}
		}
		maps.Copy(v.Values, set)
		for _, k := range del {
			delete(v.Values, k)
		}
		return v
	})
}

// move gives the session under from the key to, for ttl from now.
func (s *visits) move(ctx context.Context, from, to string, ttl time.Duration) error {
	v, _, err := s.get(ctx, from)
	if err != nil {
		return err
	}
	if err := s.st.Delete(ctx, sessionKey(from)); err != nil {
		return err
	}
	if v == nil {
		return nil
	}
	v.Expires = time.Now().Add(ttl).UnixMilli()
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.st.Set(ctx, sessionKey(to), b, ttl+sessionGrace)
}

// userOf is who the session under key is signed in as; "" for no one. A
// sign-in from before its user was revoked (revoke_user, on any engine)
// ends the session, as auth's DeleteUser does.
func (s *visits) userOf(ctx context.Context, key string) (string, error) {
	v, _, err := s.get(ctx, key)
	if err != nil || v == nil || v.User == "" {
		return "", err
	}
	u, err := s.users.get(ctx, v.User)
	if err != nil {
		return "", err
	}
	if u.Epoch != v.Epoch {
		return "", s.end(ctx, key)
	}
	return v.User, nil
}

// setUser signs the session under key in as uid ("": out), making it (to
// last VisitorTTL) when there is none.
func (s *visits) setUser(ctx context.Context, key, uid string) error {
	var epoch uint64
	if uid != "" {
		u, err := s.users.get(ctx, uid)
		if err != nil {
			return err
		}
		epoch = u.Epoch
	}
	return s.update(ctx, key, func(v *session) *session {
		if v == nil {
			if uid == "" {
				return nil
			}
			v = &session{Expires: time.Now().Add(VisitorTTL).UnixMilli()}
		}
		v.User, v.Epoch = uid, epoch
		return v
	})
}

// end removes the session under key: its values and its sign-in.
func (s *visits) end(ctx context.Context, key string) error {
	return s.st.Delete(ctx, sessionKey(key))
}

// storeDown answers a request the store failed for: a 503, the error
// logged (a shared store unreachable), never a visitor served as another.
func (v *visitors) storeDown(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("hostengine: %s %s: the store: %v", r.Method, r.URL.Path, err)
	e := &web.Error{Status: http.StatusServiceUnavailable, Message: "the session store is unavailable"}
	if v.app == nil {
		http.Error(w, e.Message, e.Status)
		return
	}
	v.app.WriteError(w, r, e, web.AcceptsHTML(r))
}

// signedIn is who key's session is signed in as; "" without sessions.
func (v *visitors) signedIn(ctx context.Context, key string) (string, error) {
	if v == nil || key == "" {
		return "", nil
	}
	return v.store.userOf(ctx, key)
}
