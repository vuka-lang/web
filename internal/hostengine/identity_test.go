package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Identity (#180) end to end, over the real sockets: LayoutManifest's app
// with users the host loads, endpoints signing in and out and checking
// passwords, and gated routes and endpoints.

type testUser struct {
	name  string
	perms []string
	roles []string
}

// idHost is a test host declaring "session" and "identity".
type idHost struct {
	*hosttest.Guarded
	pc *hostproto.Conn

	mu    sync.Mutex
	users map[string]*testUser
	loads map[string]int             // user id → load_user calls
	seen  map[string][]*host.Visitor // method → the visitors its calls carried
	// signInOnInc makes Inc's result sign user 7 in.
	signInOnInc bool
}

func (h *idHost) note(method string, v *host.Visitor) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[method] = append(h.seen[method], v)
}

func (h *idHost) last(t *testing.T, method string) *host.Visitor {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	vs := h.seen[method]
	if len(vs) == 0 {
		t.Fatalf("no %s call", method)
	}
	return vs[len(vs)-1]
}

func (h *idHost) loadsOf(uid string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.loads[uid]
}

func (h *idHost) setUser(uid string, u *testUser) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if u == nil {
		delete(h.users, uid)
	} else {
		h.users[uid] = u
	}
}

func (h *idHost) LoadUser(_ context.Context, req host.LoadUserRequest) (host.LoadUserResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loads[req.ID]++
	u := h.users[req.ID]
	if u == nil {
		return host.LoadUserResult{}, nil
	}
	return host.LoadUserResult{User: map[string]any{"name": u.name}, Perms: u.perms, Roles: u.roles}, nil
}

func (h *idHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	h.note("mount", req.Visitor)
	return h.Guarded.Mount(ctx, req)
}

func (h *idHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	h.note("event", req.Visitor)
	res, err := h.Guarded.Event(ctx, req)
	if err == nil && h.signInOnInc {
		res.Session = &host.SessionWrite{SignIn: &host.SignIn{User: "7"}}
	}
	return res, err
}

func (h *idHost) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	h.note("guard", req.Visitor)
	return h.Guarded.Guard(ctx, req)
}

func (h *idHost) Request(ctx context.Context, req host.Request) (host.Response, error) {
	h.note("request", req.Visitor)
	q := func(k string) string {
		if vs := req.Query[k]; len(vs) > 0 {
			return vs[0]
		}
		return ""
	}
	see := func(to string, w *host.SessionWrite) (host.Response, error) {
		return host.Response{Status: 303, Headers: map[string]string{"Location": to}, Session: w}, nil
	}
	switch req.Method + " " + req.Endpoint {
	case "POST /signin": // a flow that proved who the user is some other way
		return see("/", &host.SessionWrite{Set: map[string]any{"seen": true}, SignIn: &host.SignIn{User: q("u")}})
	case "POST /login": // a password check: users' passwords are "right"
		login := q("login")
		uid := map[string]string{"ann": "7", "bob": "8"}[strings.ToLower(login)]
		if q("wait") != "" {
			var w host.LoginWaitResult
			if err := h.pc.Call(ctx, "login_wait", host.LoginWaitRequest{Call: req.Visitor.Call, Login: login, User: uid}, &w); err != nil {
				return host.Response{}, err
			}
			b, _ := json.Marshal(w)
			return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: b}}, nil
		}
		if uid == "" || q("pw") != "right" {
			return see("/login?error=invalid", &host.SessionWrite{Login: &host.LoginAttempt{Login: login, User: uid}})
		}
		return see("/", &host.SessionWrite{SignIn: &host.SignIn{User: uid}, Login: &host.LoginAttempt{Login: login, User: uid, OK: true}})
	case "POST /signout":
		return see("/", &host.SessionWrite{SignOut: true, Set: map[string]any{"bye": true}})
	case "GET /me", "GET /secret":
		b, _ := json.Marshal(req.Visitor)
		return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: b}}, nil
	}
	return host.Response{Status: 404}, nil
}

func identityManifest(t *testing.T, identity map[string]any) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.LayoutManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["routes"] = append(m["routes"].([]any),
		map[string]any{"path": "/mine", "component": "Dash", "auth": map[string]any{"require": "user"}},
		map[string]any{"path": "/staff", "component": "Dash", "auth": map[string]any{"requires": []any{"staff.read"}}},
	)
	m["endpoints"] = []any{
		map[string]any{"method": "POST", "path": "/signin"},
		map[string]any{"method": "POST", "path": "/login"},
		map[string]any{"method": "POST", "path": "/signout"},
		map[string]any{"method": "GET", "path": "/me"},
		map[string]any{"method": "GET", "path": "/secret", "auth": map[string]any{"require": "user"}},
	}
	if identity != nil {
		m["identity"] = identity
	}
	b, _ := json.Marshal(m)
	return b
}

// defaultIdentity caches users for an hour, gives role staff staff.*,
// throttles after 3 failures per login, and pads no failure.
var defaultIdentity = map[string]any{
	"user_cache": "1h", "roles": map[string]any{"staff": []any{"staff.*"}},
	"throttle": map[string]any{"per_login": 3, "per_ip": 50, "window": "15m"}, "failed_login_time": "-1s",
}

// startIdentity serves idHost's app with the manifest's identity block,
// the host declaring caps.
func startIdentity(t *testing.T, identity map[string]any, caps ...string) (string, *idHost, *hostproto.Conn) {
	t.Helper()
	return startIdentityWith(t, Config{}, identity, caps...)
}

// startIdentityWith is startIdentity with the engine's cfg.
func startIdentityWith(t *testing.T, cfg Config, identity map[string]any, caps ...string) (string, *idHost, *hostproto.Conn) {
	t.Helper()
	if caps == nil {
		caps = []string{"update", "guards", "layouts", "endpoints", "session", "identity"}
	}
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ih := &idHost{
		Guarded: hosttest.NewGuarded(hosttest.LayoutBehaviors(), hosttest.LayoutGuards()),
		users: map[string]*testUser{
			"7": {name: "Ann", perms: []string{"orders.read"}},
			"8": {name: "Bob", roles: []string{"staff"}},
		},
		loads: map[string]int{}, seen: map[string][]*host.Visitor{},
	}
	h := &testHost{Fake: ih.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, hostproto.Serve(ih))
		ih.pc = pc
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	base, pc, _, _ := startEngineReady(t, h, cfg, map[string]any{"manifest": identityManifest(t, identity), "caps": caps})
	return base, ih, pc
}

// me is GET /me's visitor.
func (b *browser) me() host.Visitor {
	b.t.Helper()
	_, body := b.do("GET", "/me")
	var v host.Visitor
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		b.t.Fatalf("/me: %s", body)
	}
	return v
}

// closed waits for ws to close, returning its status.
func closed(t *testing.T, ws *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// A sign-in cycles the cookie and loads the user afresh, once: every call
// after it carries the user — the endpoint's, the gated page's render, its
// join and its events — read from the cache; the live page of the session
// before the sign-in closes. The values set with it are kept.
func TestIdentitySignIn(t *testing.T) {
	base, h, _ := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	if v := a.me(); v.User != nil || v.Call == "" {
		t.Fatalf("anonymous: %+v", v)
	}
	before := a.cookie()
	ws, _ := a.join("/")

	res, _ := a.do("POST", "/signin?u=7")
	c := visitorCookieOf(res)
	if res.StatusCode != 303 || c == nil || c.Value == before || len(res.Header["Set-Cookie"]) != 1 {
		t.Fatalf("sign-in: %d %v", res.StatusCode, res.Header["Set-Cookie"])
	}
	if s := closed(t, ws); s != 4001 {
		t.Fatalf("the old session's page: %d", s)
	}
	if n := h.loadsOf("7"); n != 1 {
		t.Fatalf("load_user calls at the sign-in: %d", n)
	}
	v := a.me()
	if v.User == nil || v.User.ID != "7" || v.User.Record.(map[string]any)["name"] != "Ann" || v.User.Perms[0] != "orders.read" || v.Values["seen"] != true {
		t.Fatalf("signed in: %+v %+v", v, v.User)
	}
	ws, html := a.join("/mine")
	if m := h.last(t, "mount"); m.User == nil || m.User.ID != "7" || m.Call == "" {
		t.Fatalf("the join's mount: %+v", m)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error != "" {
		t.Fatalf("Inc: %+v", m)
	}
	if ev := h.last(t, "event"); ev.User == nil || ev.User.ID != "7" {
		t.Fatalf("the event's visitor: %+v", ev)
	}
	if n := h.loadsOf("7"); n != 1 {
		t.Fatalf("load_user calls: %d, want 1 (cached)", n)
	}

	// the old cookie signs nobody in
	stale := newBrowser(t, base)
	u, _ := url.Parse(base)
	stale.c.Jar.SetCookies(u, []*http.Cookie{{Name: VisitorCookie, Value: before}})
	if v := stale.me(); v.User != nil {
		t.Fatalf("the old cookie: %+v", v.User)
	}
}

// Without a user cache the user is loaded once per HTTP request (auth's
// default UserCache), and a live page's events read the one it joined
// with.
func TestIdentityNoCache(t *testing.T) {
	base, h, _ := startIdentity(t, map[string]any{"failed_login_time": "-1s"})
	a := newBrowser(t, base)
	a.do("POST", "/signin?u=7") // one load
	a.me()                      // two
	a.me()                      // three
	ws, html := a.join("/mine") // the render and the join: five
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	must(t, ws)
	if n := h.loadsOf("7"); n != 5 {
		t.Fatalf("load_user calls: %d, want 5", n)
	}
}

// refresh_user drops the cached user: the next request loads it, and a
// live page loads it again at its next call. A user load_user no longer
// finds signs its session out.
func TestIdentityRefreshUser(t *testing.T) {
	base, h, pc := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	a.do("POST", "/signin?u=7")
	ws, html := a.join("/mine")
	n := h.loadsOf("7")

	h.setUser("7", &testUser{name: "Annie", perms: []string{"orders.*"}})
	if err := pc.Call(context.Background(), "refresh_user", host.RefreshUserRequest{ID: "7"}, nil); err != nil {
		t.Fatal(err)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	must(t, ws)
	if ev := h.last(t, "event"); ev.User.Record.(map[string]any)["name"] != "Annie" || ev.User.Perms[0] != "orders.*" {
		t.Fatalf("the event after refresh_user: %+v", ev.User)
	}
	if v := a.me(); v.User.Record.(map[string]any)["name"] != "Annie" {
		t.Fatalf("/me after refresh_user: %+v", v.User)
	}
	if got := h.loadsOf("7"); got != n+1 {
		t.Fatalf("load_user calls after refresh_user: %d, want %d (one, then cached)", got, n+1)
	}

	h.setUser("7", nil)
	pc.Call(context.Background(), "refresh_user", host.RefreshUserRequest{ID: "7"}, nil)
	if v := a.me(); v.User != nil {
		t.Fatalf("a gone user: %+v", v.User)
	}
	if res, _ := a.do("GET", "/mine"); res.StatusCode != 302 {
		t.Fatalf("a gone user's gated page: %d", res.StatusCode)
	}
	if err := pc.Call(context.Background(), "refresh_user", map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "no id") {
		t.Fatalf("refresh_user without an id: %v", err)
	}
}

// A sign-out ends the session — its sign-in and values — and begins
// another: a new cookie, no user, the live pages of the old one closed.
func TestIdentitySignOut(t *testing.T) {
	base, h, _ := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	a.do("POST", "/signin?u=7")
	ws, _ := a.join("/mine")
	before := a.cookie()
	res, _ := a.do("POST", "/signout")
	if c := visitorCookieOf(res); res.StatusCode != 303 || c == nil || c.Value == before {
		t.Fatalf("sign-out: %d %v", res.StatusCode, res.Header["Set-Cookie"])
	}
	if s := closed(t, ws); s != 4001 {
		t.Fatalf("the signed-out page: %d", s)
	}
	v := a.me()
	if v.User != nil || v.Values["seen"] != nil || v.Values["bye"] != true {
		t.Fatalf("signed out: %+v", v)
	}
	n := h.loadsOf("7")
	// signing in again loads the user afresh: the sign-out dropped it
	a.do("POST", "/signin?u=7")
	if h.loadsOf("7") != n+1 {
		t.Fatal("a sign-in after a sign-out read the cache")
	}
	// a sign-out of nobody changes nothing, even over a socket
	b := newBrowser(t, base)
	b.do("GET", "/")
	before = b.cookie()
	if res, _ := b.do("POST", "/signout"); visitorCookieOf(res) != nil {
		t.Fatalf("signing nobody out set a cookie: %v", res.Header["Set-Cookie"])
	}
	if b.cookie() != before {
		t.Fatal("signing nobody out rotated the session")
	}
}

// A sign-in needs an HTTP response: from a live event it is the event's
// error, as a cycle is, and nothing of it applies.
func TestIdentitySignInOverSocket(t *testing.T) {
	base, h, _ := startIdentity(t, defaultIdentity)
	h.signInOnInc = true
	a := newBrowser(t, base)
	ws, html := a.join("/")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); !strings.Contains(m.Error, "needs an HTTP response") {
		t.Fatalf("Inc: %+v", m)
	}
	if v := a.me(); v.User != nil {
		t.Fatalf("signed in over the socket: %+v", v.User)
	}
	if h.loadsOf("7") != 0 {
		t.Fatal("the refused sign-in loaded the user")
	}
}

// Failed logins lock the login after identity.throttle.per_login: a right
// password is refused then, 429 with Retry-After and auth's message;
// login_wait says so before a password is checked; another login from the
// same address isn't locked.
func TestIdentityThrottle(t *testing.T) {
	base, _, _ := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	a.do("GET", "/")
	_, w := a.do("POST", "/login?login=ann&wait=1")
	if w != `{"retry_after":0}` {
		t.Fatalf("login_wait before: %s", w)
	}
	for i := 0; i < 3; i++ {
		if res, _ := a.do("POST", "/login?login=ann&pw=wrong"); res.StatusCode != 303 || res.Header.Get("Location") != "/login?error=invalid" {
			t.Fatalf("failure %d: %d %s", i, res.StatusCode, res.Header.Get("Location"))
		}
	}
	res, body := a.do("POST", "/login?login=Ann&pw=right") // logins fold as auth's: Ann is ann
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || !strings.Contains(body, "too many failed logins; try again in 15 minutes") || visitorCookieOf(res) != nil {
		t.Fatalf("locked: %d %v %s", res.StatusCode, res.Header, body)
	}
	if v := a.me(); v.User != nil {
		t.Fatal("a locked login signed in")
	}
	_, w = a.do("POST", "/login?login=ann&wait=1")
	var lw host.LoginWaitResult
	json.Unmarshal([]byte(w), &lw)
	if lw.RetryAfter < 890 || lw.RetryAfter > 901 || !strings.Contains(lw.Message, "15 minutes") {
		t.Fatalf("login_wait locked: %s", w)
	}
	if res, _ := a.do("POST", "/login?login=bob&pw=right"); res.StatusCode != 303 || res.Header.Get("Location") != "/" {
		t.Fatalf("another login: %d", res.StatusCode)
	}
	if v := a.me(); v.User == nil || v.User.ID != "8" {
		t.Fatalf("bob: %+v", v.User)
	}
}

// A failed login's answer is padded to identity.failed_login_time (300ms
// by default), as auth's FailedLoginTime; a call naming a call that isn't
// running gets not_in_call.
func TestIdentityFailedLoginTime(t *testing.T) {
	base, _, pc := startIdentity(t, map[string]any{})
	a := newBrowser(t, base)
	a.do("GET", "/")
	start := time.Now()
	a.do("POST", "/login?login=ann&pw=wrong")
	if d := time.Since(start); d < 300*time.Millisecond {
		t.Fatalf("a failed login took %v", d)
	}
	err := pc.Call(context.Background(), "login_wait", host.LoginWaitRequest{Call: "nope", Login: "ann"}, nil)
	if err == nil || !strings.Contains(err.Error(), "not_in_call") {
		t.Fatalf("login_wait outside a call: %v", err)
	}
}

// Gates: an anonymous visitor goes to the login page with next — a page,
// an endpoint a browser asks for — and an API client gets 401; a user
// without the perms gets 403, one whose role grants them passes; an event
// of a gated page is refused once the user lost the perms.
func TestIdentityGates(t *testing.T) {
	base, h, pc := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	if res, _ := a.do("GET", "/mine"); res.StatusCode != 302 || res.Header.Get("Location") != "/login?next=%2Fmine" {
		t.Fatalf("anonymous /mine: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	req, _ := http.NewRequest("GET", base+"/secret", nil)
	req.Header.Set("Accept", "text/html")
	res, err := a.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || res.Header.Get("Location") != "/login?next=%2Fsecret" {
		t.Fatalf("anonymous browser /secret: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if res, _ := a.do("GET", "/secret"); res.StatusCode != 401 {
		t.Fatalf("anonymous API /secret: %d", res.StatusCode)
	}
	if len(h.seen["request"]) != 0 {
		t.Fatal("a refused endpoint called the host")
	}

	a.do("POST", "/signin?u=7")
	if res, _ := a.do("GET", "/staff"); res.StatusCode != 403 {
		t.Fatalf("7 at /staff: %d", res.StatusCode)
	}
	if res, _ := a.do("GET", "/secret"); res.StatusCode != 200 {
		t.Fatalf("7 at /secret: %d", res.StatusCode)
	}

	b := newBrowser(t, base)
	b.do("POST", "/signin?u=8")
	ws, html := b.join("/staff")
	h.setUser("8", &testUser{name: "Bob"})
	pc.Call(context.Background(), "refresh_user", host.RefreshUserRequest{ID: "8"}, nil)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error == "" {
		t.Fatalf("an event of a page its user can't pass any more: %+v", m)
	}
}

// The cap's preconditions fail ready: identity in the manifest, or a
// gate, from a host without the cap; the cap without the session cap.
func TestIdentityCap(t *testing.T) {
	for _, tc := range []struct {
		identity map[string]any
		caps     []string
		want     string
	}{
		{defaultIdentity, []string{"guards", "layouts", "endpoints", "session"}, "declares identity"},
		{nil, []string{"guards", "layouts", "endpoints", "session"}, "has an auth gate"},
		{nil, []string{"guards", "layouts", "endpoints", "identity"}, "without \"session\""},
	} {
		h := newTestHost(t)
		cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
		done := make(chan error, 1)
		go func() { done <- Run(context.Background(), cfg) }()
		pc := <-h.conn
		err := pc.Call(context.Background(), "ready", map[string]any{"manifest": identityManifest(t, tc.identity), "caps": tc.caps}, nil)
		var he *host.Error
		if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, tc.want) {
			t.Errorf("%v: %v, want %q", tc.caps, err, tc.want)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the engine didn't exit")
		}
	}
}

// The live check: a page whose session was signed out, or whose user —
// loaded afresh once identity.live_recheck passed — is gone or has other
// perms, closes.
func TestIdentityLiveCheck(t *testing.T) {
	users := map[string]*host.LoadUserResult{"7": {User: map[string]any{}, Perms: []string{"a"}}}
	id, _ := newIdentity(&host.IdentityConfig{LiveRecheck: "1ns"}, loaderFunc(func(uid string) host.LoadUserResult {
		if u := users[uid]; u != nil {
			return *u
		}
		return host.LoadUserResult{}
	}))
	v := &visitors{store: newVisits(), ident: id}
	vc := &visitorCtx{v: v, key: "k", live: true}
	ctx := context.WithValue(context.Background(), visitorKey{}, vc)
	v.store.setUser(ctx, "k", "7")
	if u, err := id.current(ctx, vc); err != nil || u.ID != "7" {
		t.Fatalf("current: %+v %v", u, err)
	}
	if err := id.liveCheck(ctx); err != nil {
		t.Fatalf("unchanged: %v", err)
	}
	users["7"].Perms = []string{"a", "b"}
	if err := id.liveCheck(ctx); err == nil || !strings.Contains(err.Error(), "perms changed") {
		t.Fatalf("perms changed: %v", err)
	}
	users["7"].Perms = []string{"a"}
	v.store.setUser(ctx, "k", "")
	if err := id.liveCheck(ctx); err == nil || !strings.Contains(err.Error(), "sign-in ended") {
		t.Fatalf("signed out: %v", err)
	}
	v.store.setUser(ctx, "k", "7")
	delete(users, "7")
	if err := id.liveCheck(ctx); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("gone: %v", err)
	}
}

type loaderFunc func(uid string) host.LoadUserResult

func (f loaderFunc) LoadUser(_ context.Context, req host.LoadUserRequest) (host.LoadUserResult, error) {
	return f(req.ID), nil
}

// The user cache keeps a load only when no drop happened since it began
// (auth's userCache).
func TestIdentityUserCache(t *testing.T) {
	c := &userCache{ttl: time.Hour, m: map[string]cachedUser{}}
	_, gen, _ := c.get("7")
	c.drop("7")
	c.put("7", &host.User{ID: "7"}, gen)
	if _, _, ok := c.get("7"); ok {
		t.Fatal("a load begun before a drop was kept")
	}
	_, gen, _ = c.get("7")
	c.put("7", &host.User{ID: "7"}, gen)
	if u, _, ok := c.get("7"); !ok || u.ID != "7" {
		t.Fatal("not kept")
	}
	if !safeNext("/a?b=1") || safeNext("//evil") || safeNext("/\\evil") || safeNext("https://x") {
		t.Fatal("safeNext")
	}
}
