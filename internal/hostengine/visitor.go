package hostengine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Sessions (#167): the engine owns the visitor's session for a host that
// declared the "session" cap, as a Go app's auth module owns its sign-in
// session. A cookie carries a random secret; the store keeps the session
// under the secret's SHA-256, which is also the id the host sees
// (Visitor.ID): reading either gives nobody a cookie that works. The
// engine sets the cookie on the first HTTP response a browser without one
// gets — a page's first render, an endpoint's answer — so a live page's
// socket, which has no response to set a cookie on, already carries it,
// and its events write the session's values server-side. Cycling the
// session (a sign-in) sets a new cookie, so it needs an HTTP response:
// an endpoint's, or a page's first render; over the socket it is refused,
// as a Go app's auth.SignIn is. A cycle closes the live pages of the
// session it replaced (web's CloseLive): they reload under the new one.

// VisitorCookie names the visitor's session cookie.
const VisitorCookie = "vk_visitor"

// VisitorTTL is how long a visitor's session lasts from its cookie being
// set: auth's SessionTTL default.
const VisitorTTL = 14 * 24 * time.Hour

// visitors is the engine's session machinery: the middleware reading and
// setting the cookie, the bridge filling calls' visitor and applying
// results' writes.
type visitors struct {
	store  *visits
	secure bool // the cookie's Secure flag on every response (Config.SecureCookie)
	app    *web.App
	// ident signs visitors in (identity.go), for a host declaring the
	// "identity" cap; nil otherwise. routeGate is the gate of the route
	// a page's path matches.
	ident     *identity
	routeGate func(path string) *host.Gate
	// asset reports a request for one of the manifest's static files
	// (assets.go), which gets no cookie; nil without assets.
	asset func(*http.Request) bool
	// ext is the program's own session in place of the cookie, for an
	// embedded engine (sessions_ext.go); nil: the engine's cookie.
	ext Sessions
}

// visitorCtx is a request's visitor: the session's key, and the response
// a cookie can be set on — none for a live page's run of a route.
type visitorCtx struct {
	mu   sync.Mutex
	key  string
	w    http.ResponseWriter
	r    *http.Request
	live bool

	// identity.go: the visitors it belongs to, and who it is signed in as
	v     *visitors
	ident identState
	// bearer is the request's bearer sign-in (tokens.go); nil for none
	bearer *bearerState
	// limKey and limUID memoize who the session is signed in as, for the
	// request's rate-limit counter (ratelimit.go); under mu
	limKey, limUID string
}

type visitorKey struct{}

func visitorOf(ctx context.Context) *visitorCtx {
	v, _ := ctx.Value(visitorKey{}).(*visitorCtx)
	return v
}

func (vc *visitorCtx) current() string {
	vc.mu.Lock()
	defer vc.mu.Unlock()
	return vc.key
}

// options are what installs v in the engine's app: a parked page is
// adopted only by its own visitor's join (LiveIdentity), and the CSRF
// protection knows the cookie, as auth's.
func (v *visitors) options() []web.Option {
	var check []web.Option
	if v.ident != nil {
		check = append(check, web.LiveCheck(v.ident.liveCheck))
	}
	opts := append(check,
		web.LiveIdentity(func(ctx context.Context) string {
			if vc := visitorOf(ctx); vc != nil {
				return vc.current()
			}
			return ""
		}),
		web.OptionFunc(func(app *web.App) {
			v.app = app
			if v.ident != nil {
				v.ident.app = app
			}
			app.Use(v.middleware)
		}),
	)
	if v.ext != nil {
		return append(opts, web.LiveCSRF(func(r *http.Request) string { return v.ext.Token(r.Context()) }))
	}
	return append(opts, web.SessionCookies(VisitorCookie))
}

// middleware reads the request's cookie into its context, setting one
// on a response that can carry it when the browser has none, or its
// session ended. A live page's run of a route (its join, a navigation)
// and the socket's upgrade set none: they have no response to. Nor does
// a static file's: its response stays cacheable.
func (v *visitors) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vc := &visitorCtx{v: v, w: w, r: r, live: r.Header.Get("X-Vuka-Live") != "" || r.Header.Get("Upgrade") != ""}
		if v.ext != nil {
			vc.key = externalKey(r.Context(), v.ext)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), visitorKey{}, vc)))
			return
		}
		if c, err := r.Cookie(VisitorCookie); err == nil && wellFormed(c.Value) {
			vc.key = storeKey(c.Value)
			if !vc.live {
				ended, err := v.store.ended(r.Context(), vc.key)
				if err != nil {
					v.storeDown(w, r, err) // sessions.go
					return
				}
				if ended {
					vc.key = ""
				}
			}
		}
		if v.ident != nil {
			if err := v.ident.authenticate(r.Context(), vc, r); err != nil { // tokens.go
				v.refuseBearer(w, r, err)
				return
			}
		}
		if vc.key == "" && !vc.live && vc.bearer == nil && !tokenOnly(r) && (v.asset == nil || !v.asset(r)) && crossOrigin.Check(r) == nil {
			vc.key = v.mint(vc)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), visitorKey{}, vc)))
	})
}

// crossOrigin is the app's cross-origin check (web.CSRF) without its
// trusted origins: an unsafe request another site's page sent, which the
// app refuses. Such a request mints no session: a browser leaves a Lax
// cookie off another site's POST, and a cookie set on the refusal would
// replace the visitor's session with an empty one, as a Go app's refusal
// (whose session cookie is set by a sign-in only) never does.
var crossOrigin = http.NewCrossOriginProtection()

// mint sets a new session cookie on vc's response, and returns its key.
func (v *visitors) mint(vc *visitorCtx) string {
	secret := newSecret()
	c := &http.Cookie{
		Name:     VisitorCookie,
		Value:    secret,
		Path:     "/",
		MaxAge:   int(VisitorTTL / time.Second),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   v.secure || https(vc.r),
	}
	h := vc.w.Header()
	kept := h.Values("Set-Cookie")[:0:0] // one Set-Cookie of it: a cycle replaces the first's
	for _, s := range h.Values("Set-Cookie") {
		if !strings.HasPrefix(s, VisitorCookie+"=") {
			kept = append(kept, s)
		}
	}
	h.Del("Set-Cookie")
	for _, s := range kept {
		h.Add("Set-Cookie", s)
	}
	h.Add("Set-Cookie", c.String())
	h.Set("Cache-Control", "no-store")
	return storeKey(secret)
}

// visitor is the call's visitor, as ctx's request has it; nil outside one.
// With identity its user is who the session is signed in as, loaded
// (identity.go) — an error when the host failed to load it.
func (v *visitors) visitor(ctx context.Context) (*host.Visitor, error) {
	vc := visitorOf(ctx)
	if vc == nil {
		return nil, nil
	}
	key := vc.current()
	out := &host.Visitor{ID: key, Values: map[string]any{}}
	if v.ext != nil {
		if key != "" {
			out.Values = v.ext.Values(ctx)
			if out.Values == nil {
				out.Values = map[string]any{}
			}
		}
		return out, nil
	}
	if v.ident != nil { // first: a sign-in revoked since ends its session, values and all
		u, err := v.ident.current(ctx, vc)
		if err != nil {
			return nil, err
		}
		out.User = u
		if ci := callOf(ctx); ci != nil {
			out.Call = ci.ref
		}
	}
	if key != "" {
		var err error
		if out.Values, err = v.store.values(ctx, key); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var (
	errCycleLive  = &host.Error{Code: "session_cycle_live", Message: "a session's cycle sets a cookie, which needs an HTTP response: an endpoint's request, or a page's first render — not a live page's event"}
	errNoVisitor  = &host.Error{Code: "no_session", Message: "the browser keeps no session cookie, so its session can't be written"}
	errInfoWrites = &host.Error{Code: "bad_result", Message: "an info's result writes no session: a topic's message may reach many visitors"}
)

// write applies a result's session writes to ctx's visitor's session.
// Nothing is applied when any of it can't be.
func (v *visitors) write(ctx context.Context, w *host.SessionWrite) error {
	if w.Empty() {
		return nil
	}
	if err := checkValues(w.Set); err != nil {
		return err
	}
	if v.ext != nil {
		if w.SignIn != nil || w.SignOut || w.Login != nil || w.Cycle {
			return errExternalCycle
		}
		if len(w.Set) == 0 && len(w.Delete) == 0 {
			return nil
		}
		return v.ext.Put(ctx, w.Set, w.Delete)
	}
	if w.SignIn != nil || w.SignOut || w.Login != nil {
		return v.writeIdentity(ctx, w) // identity.go
	}
	vc := visitorOf(ctx)
	if vc == nil {
		return errNoVisitor
	}
	vc.mu.Lock()
	if w.Cycle && (vc.live || vc.w == nil) {
		vc.mu.Unlock()
		return errCycleLive
	}
	if vc.key == "" {
		vc.mu.Unlock()
		return errNoVisitor
	}
	if err := v.store.apply(ctx, vc.key, w.Set, w.Delete, VisitorTTL); err != nil {
		vc.mu.Unlock()
		return err
	}
	old := vc.key
	if w.Cycle {
		vc.key = v.mint(vc)
		if err := v.store.move(ctx, old, vc.key, VisitorTTL); err != nil {
			vc.mu.Unlock()
			return err
		}
	}
	vc.mu.Unlock()
	if w.Cycle && v.app != nil {
		v.app.CloseLive(func(ctx context.Context) bool {
			pv := visitorOf(ctx)
			return pv != nil && pv.current() == old
		})
	}
	return nil
}

// checkValues refuses an empty name and a value that isn't JSON (NaN,
// say): what a session keeps comes back to the host as it was set.
func checkValues(set map[string]any) error {
	for k := range set {
		if k == "" {
			return &host.Error{Code: "bad_result", Message: "a session value with an empty name"}
		}
	}
	if _, err := json.Marshal(set); err != nil {
		return &host.Error{Code: "bad_result", Message: "a session value: " + err.Error()}
	}
	return nil
}

// visitorBridge is a bridge giving its calls the visitor and applying
// their results' session writes (a host declaring "session").
type visitorBridge struct {
	host.HostBridge
	v *visitors
}

func (b visitorBridge) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	ctx, done := b.v.begin(ctx)
	defer done()
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.MountResult{}, err
	}
	res, err := b.HostBridge.Mount(ctx, req)
	if err == nil {
		if err = b.v.write(ctx, res.Session); err != nil {
			return host.MountResult{}, err
		}
	}
	res.Session = nil
	return res, err
}

func (b visitorBridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	ctx, done := b.v.begin(ctx)
	defer done()
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.StateResult{}, err
	}
	if err := b.gateEvent(ctx); err != nil { // identity.go
		return host.StateResult{}, err
	}
	res, err := b.HostBridge.Event(ctx, req)
	return b.wrote(ctx, res, err)
}

func (b visitorBridge) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.StateResult{}, err
	}
	res, err := b.HostBridge.Info(ctx, req)
	if err == nil && !res.Session.Empty() {
		return host.StateResult{}, errInfoWrites
	}
	res.Session = nil
	return res, err
}

func (b visitorBridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.StateResult{}, err
	}
	res, err := update(ctx, b.HostBridge, req)
	return b.wrote(ctx, res, err)
}

func (b visitorBridge) wrote(ctx context.Context, res host.StateResult, err error) (host.StateResult, error) {
	if err == nil {
		if err = b.v.write(ctx, res.Session); err != nil {
			return host.StateResult{}, err
		}
	}
	res.Session = nil
	return res, err
}

// Context gives a context call the visitor, whose personal values the
// host computes from it (context.go records it as their input).
func (b visitorBridge) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.ContextResult{}, err
	}
	return contextCall(ctx, b.HostBridge, req)
}

func (b visitorBridge) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.GuardResult{}, err
	}
	return guard(ctx, b.HostBridge, req)
}

func (b visitorBridge) Request(ctx context.Context, req host.Request) (host.Response, error) {
	ctx, done := b.v.begin(ctx)
	defer done()
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.Response{}, err
	}
	res, err := request(ctx, b.HostBridge, req)
	if err == nil {
		if err = b.v.write(ctx, res.Session); err != nil {
			return host.Response{}, err
		}
	}
	res.Session = nil
	return res, err
}

// newSecret is 32 random bytes, base64url: a session's cookie value.
func newSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("hostengine: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// storeKey is what the store keeps for a secret, and the host sees: its
// SHA-256, hex.
func storeKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// wellFormed reports whether a cookie's value could be newSecret's.
func wellFormed(s string) bool {
	if len(s) != 43 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func https(r *http.Request) bool {
	return r != nil && (r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https")
}
