package hostengine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"maps"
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

// visits is the sessions' values, in the engine's memory as Go's
// auth.MemorySessions keeps its sessions: lost when the engine exits, and
// not shared between engines. A session's entry is made by its first
// write; a visitor who never had a value set has none.
type visits struct {
	mu     sync.Mutex
	m      map[string]*visit
	writes int
}

type visit struct {
	values  map[string]any
	expires time.Time
	user    string // who the session is signed in as (identity.go); "" for no one
}

func newVisits() *visits { return &visits{m: map[string]*visit{}} }

// values is a copy of the values of the session under key: an empty map
// for none, or one that ended (which is dropped).
func (s *visits) values(key string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.live(key, time.Now())
	if v == nil {
		return map[string]any{}
	}
	return maps.Clone(v.values)
}

// live is key's session when it hasn't ended; s.mu held.
func (s *visits) live(key string, now time.Time) *visit {
	v := s.m[key]
	if v != nil && now.After(v.expires) {
		delete(s.m, key)
		return nil
	}
	return v
}

// ended reports whether key's session ended, dropping it.
func (s *visits) ended(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.m[key]
	return v != nil && s.live(key, time.Now()) == nil
}

// apply sets and deletes values of key's session, making it (to last
// ttl) when it has none.
func (s *visits) apply(key string, set map[string]any, del []string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	v := s.live(key, now)
	if v == nil {
		if len(set) == 0 {
			return
		}
		v = &visit{values: map[string]any{}, expires: now.Add(ttl)}
		s.m[key] = v
	}
	maps.Copy(v.values, set)
	for _, k := range del {
		delete(v.values, k)
	}
	if s.writes++; s.writes%1000 == 0 { // drop the ended now and then
		for k, v := range s.m {
			if now.After(v.expires) {
				delete(s.m, k)
			}
		}
	}
}

// move gives the session under from the key to, for ttl from now.
func (s *visits) move(from, to string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.live(from, time.Now())
	delete(s.m, from)
	if v != nil {
		v.expires = time.Now().Add(ttl)
		s.m[to] = v
	}
}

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
	return append(check,
		web.LiveIdentity(func(ctx context.Context) string {
			if vc := visitorOf(ctx); vc != nil {
				return vc.current()
			}
			return ""
		}),
		web.SessionCookies(VisitorCookie),
		web.OptionFunc(func(app *web.App) {
			v.app = app
			if v.ident != nil {
				v.ident.app = app
			}
			app.Use(v.middleware)
		}),
	)
}

// middleware reads the request's cookie into its context, setting one
// on a response that can carry it when the browser has none, or its
// session ended. A live page's run of a route (its join, a navigation)
// and the socket's upgrade set none: they have no response to. Nor does
// a static file's: its response stays cacheable.
func (v *visitors) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vc := &visitorCtx{v: v, w: w, r: r, live: r.Header.Get("X-Vuka-Live") != "" || r.Header.Get("Upgrade") != ""}
		if c, err := r.Cookie(VisitorCookie); err == nil && wellFormed(c.Value) {
			vc.key = storeKey(c.Value)
			if v.store.ended(vc.key) && !vc.live {
				vc.key = ""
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
	if key != "" {
		out.Values = v.store.values(key)
	}
	if v.ident != nil {
		u, err := v.ident.current(ctx, vc)
		if err != nil {
			return nil, err
		}
		out.User = u
		if ci := callOf(ctx); ci != nil {
			out.Call = ci.ref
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
	v.store.apply(vc.key, w.Set, w.Delete, VisitorTTL)
	old := vc.key
	if w.Cycle {
		vc.key = v.mint(vc)
		v.store.move(old, vc.key, VisitorTTL)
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
