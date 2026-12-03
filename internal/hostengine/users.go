package hostengine

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/vuka-lang/web/v2/internal/store"
)

// Users' records on the engine's store (#226): per user, "u:" and its id,
// what moves when the host refreshes or revokes it —
//
//   - its permission version, moved by refresh_user, a sign-out and
//     revoke_user: a request or live page holding the user loaded at
//     another version loads it again (auth's Refresh);
//   - its sign-in epoch, moved by revoke_user: sessions signed in and
//     tokens issued at an earlier epoch no longer sign anyone in (auth's
//     DeleteUser on its stores — an epoch reaches every engine's copy
//     without a scan);
//   - when it was revoked, which refuses its JWTs issued before (auth's
//     epochs).
//
// With a shared store every engine reads the same record, so a refresh or
// revocation on one reaches the next call on every other.

type userRec struct {
	Ver     uint64 `json:"v,omitempty"`
	Epoch   uint64 `json:"e,omitempty"`
	Revoked int64  `json:"r,omitempty"` // Unix ns; 0 never
}

// userRecs reads and moves users' records.
type userRecs struct {
	st   store.Store
	last sync.Map // uid → userRec: the last read, kept for a store that fails
}

func newUserRecs(st store.Store) *userRecs { return &userRecs{st: st} }

func userKey(uid string) string { return store.Key("u:", uid) }

// get is uid's record; the zero record for a user never moved.
func (u *userRecs) get(ctx context.Context, uid string) (userRec, error) {
	var r userRec
	b, ok, err := u.st.Get(ctx, userKey(uid))
	if err != nil || !ok {
		return r, err
	}
	err = json.Unmarshal(b, &r)
	return r, err
}

// storeTimeout bounds a store call made outside a request.
const storeTimeout = 5 * time.Second

// version is uid's permission version. A store that fails is logged and
// the version last read stands, so nothing reloads on a blip.
func (u *userRecs) version(uid string) uint64 {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	r, err := u.get(ctx, uid)
	if err != nil {
		log.Printf("hostengine: reading user %s's version from the store: %v", uid, err)
		if v, ok := u.last.Load(uid); ok {
			return v.(userRec).Ver
		}
		return 0
	}
	if r.Ver != 0 {
		u.last.Store(uid, r)
	}
	return r.Ver
}

// move moves uid's permission version, and with revoke its sign-in epoch
// and revocation time.
func (u *userRecs) move(ctx context.Context, uid string, revoke bool) error {
	_, err := store.Update(ctx, u.st, userKey(uid), func(old []byte) ([]byte, time.Duration, error) {
		var r userRec
		if old != nil {
			json.Unmarshal(old, &r)
		}
		r.Ver++
		if revoke {
			r.Epoch++
			r.Revoked = time.Now().UnixNano()
		}
		b, err := json.Marshal(r)
		return b, 0, err
	})
	return err
}

// revoked reports whether a credential of uid issued at iat (zero:
// unknown) was revoked since (auth's epochs.revoked). A store that fails
// refuses it.
func (u *userRecs) revoked(ctx context.Context, uid string, iat time.Time) bool {
	r, err := u.get(ctx, uid)
	if err != nil {
		log.Printf("hostengine: reading user %s's revocation from the store: %v", uid, err)
		return true
	}
	return r.Revoked != 0 && (iat.IsZero() || !iat.After(time.Unix(0, r.Revoked)))
}
