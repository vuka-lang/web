package hostengine

import (
	"context"
	"encoding/json"
	"time"

	"github.com/vuka-lang/web/v2/internal/store"
)

// The bearer tokens on the engine's store (#226, auth's TokenStore): "t:"
// and the token's SHA-256 — never the token — holding its user, name,
// times and its user's sign-in epoch at issue (users.go), kept until it
// expires. With a shared store a token survives the engine's restart and
// every engine takes it; revoke_user moves the epoch, which ends every
// token issued before without finding them.

type tokenStore struct {
	st    store.Store
	users *userRecs
}

type tokenEntry struct {
	user, name       string
	created, expires time.Time
	epoch            uint64
}

type tokenRec struct {
	User    string `json:"u"`
	Name    string `json:"n,omitempty"`
	Created int64  `json:"c"` // Unix ms
	Expires int64  `json:"x"` // Unix ms
	Epoch   uint64 `json:"e,omitempty"`
}

func tokenKey(key string) string { return store.Key("t:", key) }

// get is the token under key: ok false when there is none, or its user was
// revoked since it was issued.
func (s *tokenStore) get(ctx context.Context, key string) (tokenEntry, bool, error) {
	b, ok, err := s.st.Get(ctx, tokenKey(key))
	if err != nil || !ok {
		return tokenEntry{}, false, err
	}
	var r tokenRec
	if err := json.Unmarshal(b, &r); err != nil {
		return tokenEntry{}, false, err
	}
	u, err := s.users.get(ctx, r.User)
	if err != nil {
		return tokenEntry{}, false, err
	}
	if u.Epoch != r.Epoch {
		return tokenEntry{}, false, s.delete(ctx, key)
	}
	return tokenEntry{user: r.User, name: r.Name, created: time.UnixMilli(r.Created), expires: time.UnixMilli(r.Expires), epoch: r.Epoch}, true, nil
}

// save keeps t under key until it expires, at its user's epoch now.
func (s *tokenStore) save(ctx context.Context, key string, t tokenEntry) error {
	u, err := s.users.get(ctx, t.user)
	if err != nil {
		return err
	}
	b, err := json.Marshal(tokenRec{User: t.user, Name: t.name, Created: t.created.UnixMilli(), Expires: t.expires.UnixMilli(), Epoch: u.Epoch})
	if err != nil {
		return err
	}
	return s.st.Set(ctx, tokenKey(key), b, time.Until(t.expires))
}

func (s *tokenStore) delete(ctx context.Context, key string) error {
	return s.st.Delete(ctx, tokenKey(key))
}
