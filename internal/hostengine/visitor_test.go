package hostengine

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Sessions (#167) end to end, over the real sockets: LayoutManifest's
// app whose Dash keeps its count in the visitor's session (a cart's
// count), whose signed_in guard reads the session's user, and whose
// endpoints sign in (a cycle) and show the visitor.

// sessHost is a test host declaring "session": hosttest's Guarded, with
// Dash's count read from and written to the visitor's session.
type sessHost struct {
	*hosttest.Guarded
	mu   sync.Mutex
	seen map[string][]*host.Visitor // method → the visitors its calls carried
	// cycleOnInc makes Inc's result cycle the session, too.
	cycleOnInc bool
}

func (h *sessHost) note(method string, v *host.Visitor) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[method] = append(h.seen[method], v)
}

func (h *sessHost) last(t *testing.T, method string) *host.Visitor {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	vs := h.seen[method]
	if len(vs) == 0 {
		t.Fatalf("no %s call", method)
	}
	return vs[len(vs)-1]
}

func (h *sessHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	h.note("mount", req.Visitor)
	res, err := h.Guarded.Mount(ctx, req)
	if err == nil && req.Component == "Dash" && req.Visitor != nil {
		res.State["count"] = hosttest.Num(req.Visitor.Values["count"])
	}
	return res, err
}

func (h *sessHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	h.note("event", req.Visitor)
	res, err := h.Guarded.Event(ctx, req)
	if err == nil && req.Event == "Inc" {
		res.Session = &host.SessionWrite{Set: map[string]any{"count": res.State["count"]}, Cycle: h.cycleOnInc}
	}
	return res, err
}

func (h *sessHost) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	h.note("guard", req.Visitor)
	return h.Guarded.Guard(ctx, req)
}

func (h *sessHost) Request(_ context.Context, req host.Request) (host.Response, error) {
	h.note("request", req.Visitor)
	switch req.Method + " " + req.Endpoint {
	case "POST /signin":
		return host.Response{Status: 303, Headers: map[string]string{"Location": "/accounts/7"},
			Session: &host.SessionWrite{Set: map[string]any{"user": "ann"}, Cycle: true}}, nil
	case "POST /cart/clear":
		return host.Response{Status: 204, Session: &host.SessionWrite{Delete: []string{"count"}}}, nil
	case "GET /me":
		b, _ := json.Marshal(req.Visitor)
		return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: b}}, nil
	}
	return host.Response{Status: 404}, nil
}

func sessionManifest(t *testing.T) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.LayoutManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["endpoints"] = []any{
		map[string]any{"method": "POST", "path": "/signin"},
		map[string]any{"method": "POST", "path": "/cart/clear"},
		map[string]any{"method": "GET", "path": "/me"},
	}
	b, _ := json.Marshal(m)
	return b
}

// startSessions serves sessHost's app, the host declaring caps.
func startSessions(t *testing.T, cfg Config, caps ...string) (string, *sessHost) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	gs := hosttest.LayoutGuards()
	gs["signed_in"] = func(req host.GuardRequest) (host.GuardResult, error) {
		if req.Visitor != nil && req.Visitor.Values["user"] != nil {
			return host.GuardResult{OK: true}, nil
		}
		return host.GuardResult{Redirect: "/login?next=" + url.QueryEscape(req.URL)}, nil
	}
	sh := &sessHost{Guarded: hosttest.NewGuarded(hosttest.LayoutBehaviors(), gs), seen: map[string][]*host.Visitor{}}
	h := &testHost{Fake: sh.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(sh))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	base, _, _, _ := startEngineReady(t, h, cfg, map[string]any{"manifest": sessionManifest(t), "caps": caps})
	return base, sh
}

// browser is a client keeping its cookies, as a browser does.
type browser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func newBrowser(t *testing.T, base string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, base: base, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(method, path string) (*http.Response, string) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.base+path, nil)
	if method != "GET" {
		req.Header.Set("Origin", b.base)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func (b *browser) cookie() string {
	u, _ := url.Parse(b.base)
	for _, c := range b.c.Jar.Cookies(u) {
		if c.Name == VisitorCookie {
			return c.Value
		}
	}
	return ""
}

// join loads path and joins its live page with the browser's cookies.
func (b *browser) join(path string) (*websocket.Conn, string) {
	b.t.Helper()
	res, html := b.do("GET", path)
	m := tokenRe.FindStringSubmatch(html)
	if res.StatusCode != 200 || m == nil {
		b.t.Fatalf("%s: %d, not a live page: %s", path, res.StatusCode, html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": {b.base}}
	if c := b.cookie(); c != "" {
		hdr.Set("Cookie", VisitorCookie+"="+c)
	}
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(b.base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { ws.CloseNow() })
	send(b.t, ws, map[string]any{"type": "join", "ref": 1})
	r := must(b.t, ws)
	if r.Type != live.Render || r.Ref != 1 {
		b.t.Fatalf("join: %+v", r)
	}
	return ws, r.HTML
}

func visitorCookieOf(res *http.Response) *http.Cookie {
	for _, c := range res.Cookies() {
		if c.Name == VisitorCookie {
			return c
		}
	}
	return nil
}

// A session value an event sets reaches the next request of the same
// browser — the page's mount reads it; the cookie is set once, on the
// first response, HttpOnly, Lax, for the whole site and the session's
// TTL; the visitor's id is the cookie's hash, not its value; another
// browser is another visitor; an endpoint reads and writes the session.
func TestSessionsEndToEnd(t *testing.T) {
	base, h := startSessions(t, Config{}, "update", "guards", "layouts", "endpoints", "session")
	a := newBrowser(t, base)

	res, page := a.do("GET", "/")
	c := visitorCookieOf(res)
	if res.StatusCode != 200 || c == nil || !strings.Contains(page, `<p class="dash">0<button`) {
		t.Fatalf("GET /: %d %v %s", res.StatusCode, res.Header["Set-Cookie"], page)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != int(VisitorTTL/time.Second) || c.Secure {
		t.Fatalf("the cookie: %s", res.Header.Get("Set-Cookie"))
	}
	v := h.last(t, "mount")
	if v == nil || v.ID != storeKey(c.Value) || v.ID == c.Value || len(v.Values) != 0 || v.User != nil {
		t.Fatalf("mount's visitor: %+v", v)
	}
	id := v.ID

	if res, _ := a.do("GET", "/bare"); visitorCookieOf(res) != nil {
		t.Fatal("a browser with a cookie got another")
	}
	ws, html := a.join("/")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error != "" {
		t.Fatalf("Inc: %+v", m)
	}
	if ev := h.last(t, "event"); ev == nil || ev.ID != id || len(ev.Values) != 0 {
		t.Fatalf("event's visitor: %+v", ev)
	}

	// the next request of the same browser reads it
	_, page = a.do("GET", "/")
	if !strings.Contains(page, `<p class="dash">1<button`) {
		t.Fatalf("reload: %s", page)
	}
	if v := h.last(t, "mount"); v.ID != id || hosttest.Num(v.Values["count"]) != 1 {
		t.Fatalf("reload's visitor: %+v", v)
	}

	// another browser is another visitor
	b := newBrowser(t, base)
	_, page = b.do("GET", "/")
	if !strings.Contains(page, `<p class="dash">0<button`) {
		t.Fatalf("b: %s", page)
	}
	if v := h.last(t, "mount"); v.ID == id || len(v.Values) != 0 {
		t.Fatalf("b's visitor: %+v", v)
	}

	// an endpoint sees the visitor, and writes the session
	_, me := a.do("GET", "/me")
	if !strings.Contains(me, `"id":"`+id+`"`) || !strings.Contains(me, `"values":{"count":1}`) || !strings.Contains(me, `"user":null`) {
		t.Fatalf("/me: %s", me)
	}
	if res, _ := a.do("POST", "/cart/clear"); res.StatusCode != 204 || visitorCookieOf(res) != nil {
		t.Fatalf("clear: %d %v", res.StatusCode, res.Header["Set-Cookie"])
	}
	if _, me := a.do("GET", "/me"); !strings.Contains(me, `"values":{}`) {
		t.Fatalf("/me after clear: %s", me)
	}
}

// A guard sees the visitor's session: signed_in redirects a visitor with
// no user to the login page, and passes one an endpoint signed in. The
// sign-in cycles the session: a new cookie, a new id, the values kept,
// the old cookie worth nothing — and the live pages of the old session
// close (4001) to reload under the new one.
func TestSessionsGuardAndCycle(t *testing.T) {
	base, h := startSessions(t, Config{}, "update", "guards", "layouts", "endpoints", "session")
	a := newBrowser(t, base)
	if res, _ := a.do("GET", "/accounts/7"); res.StatusCode != 302 || res.Header.Get("Location") != "/login?next=%2Faccounts%2F7" {
		t.Fatalf("signed out: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	g := h.last(t, "guard")
	if g == nil || g.ID == "" || len(g.Values) != 0 {
		t.Fatalf("guard's visitor: %+v", g)
	}
	before, oldID := a.cookie(), g.ID

	ws, html := a.join("/")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	must(t, ws)

	res, _ := a.do("POST", "/signin")
	c := visitorCookieOf(res)
	if res.StatusCode != 303 || c == nil || c.Value == before || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || len(res.Header["Set-Cookie"]) != 1 {
		t.Fatalf("sign-in: %d %v", res.StatusCode, res.Header["Set-Cookie"])
	}
	// the page of the old session closes
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, _, err := ws.Read(ctx)
		if err == nil {
			continue
		}
		if websocket.CloseStatus(err) != 4001 {
			t.Fatalf("the old session's page: %v", err)
		}
		break
	}

	res, body := a.do("GET", "/accounts/7")
	if res.StatusCode != 200 || !strings.Contains(body, "account 7") {
		t.Fatalf("signed in: %d %s", res.StatusCode, body)
	}
	g = h.last(t, "guard")
	if g.ID == oldID || g.ID != storeKey(c.Value) || g.Values["user"] != "ann" || hosttest.Num(g.Values["count"]) != 1 {
		t.Fatalf("guard after sign-in: %+v", g)
	}

	// the cookie from before the sign-in is worth nothing
	stale := newBrowser(t, base)
	u, _ := url.Parse(base)
	stale.c.Jar.SetCookies(u, []*http.Cookie{{Name: VisitorCookie, Value: before}})
	if _, me := stale.do("GET", "/me"); !strings.Contains(me, `"values":{}`) {
		t.Fatalf("the old cookie: %s", me)
	}
}

// A cycle needs an HTTP response: an event's is the event's error, and
// nothing of its write is applied.
func TestSessionsCycleOverSocket(t *testing.T) {
	base, h := startSessions(t, Config{}, "update", "guards", "layouts", "endpoints", "session")
	h.cycleOnInc = true
	a := newBrowser(t, base)
	ws, html := a.join("/")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); !strings.Contains(m.Error, "needs an HTTP response") {
		t.Fatalf("Inc: %+v", m)
	}
	if _, me := a.do("GET", "/me"); !strings.Contains(me, `"values":{}`) {
		t.Fatalf("/me: %s", me)
	}
}

// Without the session cap no cookie is set and calls carry no visitor;
// with --secure-cookie the cookie is Secure on plain HTTP.
func TestSessionsCap(t *testing.T) {
	base, h := startSessions(t, Config{}, "update", "guards", "layouts", "endpoints")
	res, _ := newBrowser(t, base).do("GET", "/")
	if len(res.Header["Set-Cookie"]) != 0 || h.last(t, "mount") != nil {
		t.Fatalf("no cap: %v %+v", res.Header["Set-Cookie"], h.last(t, "mount"))
	}
	base, _ = startSessions(t, Config{SecureCookie: true}, "guards", "session")
	res, _ = newBrowser(t, base).do("GET", "/bare")
	if c := visitorCookieOf(res); c == nil || !c.Secure {
		t.Fatalf("secure: %v", res.Header["Set-Cookie"])
	}
}

// The store's writes and lifetime; an info's result writes no session.
func TestVisitsStore(t *testing.T) {
	s, ctx := newVisits(), context.Background()
	values := func(key string) map[string]any {
		v, err := s.values(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	s.apply(ctx, "k", nil, []string{"x"}, time.Hour)
	if s.st.(*store.MemoryStore).Len() != 0 {
		t.Fatal("a delete made a session")
	}
	s.apply(ctx, "k", map[string]any{"a": 1.0, "b": "x"}, nil, time.Hour)
	s.apply(ctx, "k", map[string]any{"a": 2.0}, []string{"b"}, time.Hour)
	if got := js(values("k")); got != `{"a":2}` {
		t.Fatalf("values %s", got)
	}
	s.move(ctx, "k", "n", time.Hour)
	if len(values("k")) != 0 || js(values("n")) != `{"a":2}` {
		t.Fatal("move")
	}
	s.apply(ctx, "e", map[string]any{"a": 1.0}, nil, -time.Second)
	if ended, _ := s.ended(ctx, "e"); !ended || len(values("e")) != 0 {
		t.Fatal("an ended session")
	}
	if checkValues(map[string]any{"": 1}) == nil {
		t.Fatal("an empty name")
	}
	b := visitorBridge{HostBridge: infoWriter{}, v: &visitors{store: s}}
	if _, err := b.Info(context.Background(), host.InfoRequest{}); err != errInfoWrites {
		t.Fatalf("info: %v", err)
	}
	if wellFormed("short") || !wellFormed(newSecret()) {
		t.Fatal("wellFormed")
	}
}

type infoWriter struct{ host.HostBridge }

func (infoWriter) Info(context.Context, host.InfoRequest) (host.StateResult, error) {
	return host.StateResult{State: map[string]any{}, Session: &host.SessionWrite{Set: map[string]any{"a": 1}}}, nil
}
