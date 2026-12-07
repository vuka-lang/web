package hostengine

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Sessions is a program's own session standing in for the engine's visitor
// cookie (vk_visitor): an embedded engine inside a framework that already
// has a session, a CSRF token and a sign-in. The engine then sets no
// cookie of its own and keeps no session of its own:
//
//   - the visitor is the program's session — Visitor.ID is the SHA-256 of
//     ID, so the page never learns the session's secret — and a request
//     with no session has no visitor;
//   - the values a host writes with its session writes live in the
//     program's session (Values, Put), where its own code reads them too;
//   - the sign-in is the program's: a result's sign_in, sign_out, login or
//     cycle is refused (the program signs its users in), and the engine
//     reads who a request is from the request itself, as the host's
//     identity bridge answers it;
//   - the runtime sends the program's CSRF token (Token) with every POST,
//     for the program's middleware to check.
//
// The ctx every method takes carries the request the program's middleware
// ran on; a call with none (a socket's event on a context without the
// request) has no session: ID "", no values, Put refused.
type Sessions interface {
	// ID is the id of the session ctx's request carries; "" for none.
	ID(ctx context.Context) string
	// Token is the session's CSRF token; "" for none.
	Token(ctx context.Context) string
	// Values are the values the engine keeps in the session.
	Values(ctx context.Context) map[string]any
	// Put sets and deletes values of the session. It may refuse (an error)
	// where the session can no longer be written: a response already on
	// its way.
	Put(ctx context.Context, set map[string]any, del []string) error
	// User is who ctx's request is signed in as, from the program's own
	// sign-in: what {ctx.user} and ctx.can read. nil for no one.
	User(ctx context.Context) *SessionUser
}

// SessionUser is the program's signed-in user as the engine reads it.
type SessionUser struct {
	ID     string
	Perms  []string
	Record any // what {ctx.user.name} reads fields of
}

var (
	errExternalCycle = &host.Error{Code: "session_external", Message: "the program's own session is in use: its code signs users in and out and rotates the session, not the page"}
)

// externalKey is the visitor key of the request ctx carries, from the
// program's session id.
func externalKey(ctx context.Context, s Sessions) string {
	if id := s.ID(ctx); id != "" {
		return storeKey(id)
	}
	return ""
}

// CloseLive closes the live pages match selects, as web's CloseLive does:
// they load again.
func (a *Attached) CloseLive(match func(ctx context.Context) bool) int {
	app := a.e.app.Load()
	if app == nil {
		return 0
	}
	return app.CloseLive(match)
}

// CloseSession closes the live pages of the program's session id.
func (a *Attached) CloseSession(id string) int {
	key := storeKey(id)
	return a.CloseLive(func(ctx context.Context) bool {
		vc := visitorOf(ctx)
		return vc != nil && vc.current() == key
	})
}
