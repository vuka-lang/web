package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Template variables (#181) end to end, over the real socket: a shop
// whose layout shows the site's title and the visitor's cart, read from
// the host's context processors, and a page showing the built-ins.

const contextManifest = `{"v":0,"name":"shop",
 "routes":[{"path":"/","component":"Home","layouts":["site"],"title":"Home"},{"path":"/b/{id}","component":"Plain"}],
 "context":[{"name":"site","fields":["title","year"]},{"name":"cart","fields":["count"],"personal":true}],
 "layouts":[{"name":"site","ir":{"s":["<div class=\"site\"><header>","</header><span class=\"cart\">","</span>","<footer>","</footer></div>"],"d":[
   {"t":"v","p":["site","title"],"esc":"text"},{"t":"v","p":["cart","count"],"esc":"text"},{"t":"slot"},{"t":"v","p":["site","year"],"esc":"text"}]}}],
 "components":[
  {"name":"Home","ir":{"s":["<main><h1>","</h1><p class=\"n\">","</p><button","></button><button","></button></main>"],"d":[
    {"t":"v","p":["site","title"],"esc":"text"},{"t":"v","p":["n"],"esc":"text"},{"t":"send","event":"Add"},{"t":"send","event":"Inc"}]},
   "state":{"n":{"kind":"int"}},"events":["Add","Inc"]},
  {"name":"Plain","ir":{"s":["<main><p class=\"path\">","</p><p class=\"q\">","</p><p class=\"id\">","</p><p class=\"page\">","|","|","</p><form><input type=\"hidden\" name=\"csrf\" value=\"","\"></form></main>"],"d":[
    {"t":"v","p":["request","path"],"esc":"text"},{"t":"v","p":["request","query","tab"],"esc":"text"},{"t":"v","p":["request","params","id"],"esc":"text"},
    {"t":"v","p":["page","title"],"esc":"text"},{"t":"v","p":["page","component"],"esc":"text"},{"t":"v","p":["page","route"],"esc":"text"},
    {"t":"v","p":["csrfToken"],"esc":"attr"}]},
   "state":{},"events":[]}]}`

// shopHost is the shop's host: its Add puts an item in the cart (the
// host's own store) and refreshes cart; Inc changes the page's state
// alone. It answers the context call, recording each.
type shopHost struct {
	*hosttest.Fake
	mu      sync.Mutex
	cart    int
	refresh []string
	ctxs    []host.ContextRequest
}

func (s *shopHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	res, err := s.Fake.Event(ctx, req)
	if req.Event == "Add" {
		s.mu.Lock()
		s.cart++
		res.Refresh = s.refresh
		s.mu.Unlock()
	}
	return res, err
}

func (s *shopHost) Context(_ context.Context, req host.ContextRequest) (host.ContextResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctxs = append(s.ctxs, req)
	switch req.Name {
	case "site":
		return host.ContextResult{Values: map[string]any{"title": "Shop", "year": 2026}}, nil
	case "cart":
		return host.ContextResult{Values: map[string]any{"count": s.cart}}, nil
	}
	return host.ContextResult{}, &host.Error{Code: "unknown_context", Message: req.Name}
}

// contexts is how many context calls each variable had.
func (s *shopHost) contexts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for _, c := range s.ctxs {
		out[c.Name]++
	}
	return out
}

func newShopHost(t *testing.T) (*testHost, *shopHost) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	inc := func(st map[string]any, _ []any) (map[string]any, error) {
		return map[string]any{"n": hosttest.Num(st["n"]) + 1}, nil
	}
	s := &shopHost{Fake: hosttest.NewFake(map[string]hosttest.Behavior{
		"Home":  {Events: map[string]func(map[string]any, []any) (map[string]any, error){"Add": inc, "Inc": inc}},
		"Plain": {},
	}), refresh: []string{"cart"}}
	h := &testHost{Fake: s.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(s))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, s
}

func startShop(t *testing.T) (string, *testHost, *shopHost) {
	t.Helper()
	h, s := newShopHost(t)
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{
		"manifest": json.RawMessage(contextManifest),
		"caps":     []string{"layouts", "context"},
	})
	if !reflect.DeepEqual(ready.Caps, []string{"layouts", "context"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	return base, h, s
}

// joinTrees joins the page at path on protocol v2 (render trees): the
// socket, and the first render.
func joinTrees(t *testing.T, base, path string) (*websocket.Conn, live.ServerMessage) {
	t.Helper()
	_, page := get(t, base+path)
	tok := tokenRe.FindStringSubmatch(page)
	if tok == nil {
		t.Fatalf("%s: not a live page: %s", path, page)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+tok[1], &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	send(t, ws, map[string]any{"type": "join", "ref": 1, "v": 2})
	m := must(t, ws)
	if m.Type != live.Render || m.V != 2 {
		t.Fatalf("v2 join: %+v", m)
	}
	return ws, m
}

// A layout and its page read the host's variables: one context call per
// variable per request however many reads, the values never in the
// page's state; an event that refreshes nothing calls nothing, and one
// whose result refreshes cart calls the host for cart alone, its reply
// carrying the cart's spot and nothing of the site's.
func TestEngineContext(t *testing.T) {
	base, h, s := startShop(t)
	code, page := get(t, base+"/")
	for _, want := range []string{"<title>Home</title>", `<header>Shop</header><span class="cart">0</span>`, "<h1>Shop</h1>", "<footer>2026</footer>"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("GET /: %d, no %s in %s", code, want, page)
		}
	}
	if got := s.contexts(); got["site"] != 1 || got["cart"] != 1 {
		t.Fatalf("GET /: context calls %v", got)
	}
	if c := s.ctxs[0]; c.URL != "/" || c.Params == nil {
		t.Fatalf("a context call's params: %+v", c)
	}
	ws, first := joinTrees(t, base, "/")
	if js := js(first); !strings.Contains(js, "Shop") || !strings.Contains(js, "2026") {
		t.Fatalf("join: %s", js)
	}
	joined := s.contexts()
	if joined["site"] != 3 || joined["cart"] != 3 {
		t.Fatalf("a second load and its join: context calls %v, want 3 each (one per request)", joined)
	}

	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": "c1:Inc", "event": "click"})
	if m := must(t, ws); m.Error != "" || !strings.Contains(js(m), `"1"`) {
		t.Fatalf("Inc: %+v", m)
	}
	if got := s.contexts(); !reflect.DeepEqual(got, joined) {
		t.Fatalf("an event refreshing nothing called the host: %v, %v at the join", got, joined)
	}

	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": "c1:Add", "event": "click"})
	m := must(t, ws)
	patch := js(m)
	if m.Error != "" || len(m.Trees) != 1 || m.Trees[0].Full || !strings.Contains(patch, `"1"`) && !strings.Contains(patch, `"2"`) {
		t.Fatalf("Add: %s", patch)
	}
	if strings.Contains(patch, "Shop") || strings.Contains(patch, "2026") || strings.Contains(patch, "<header") {
		t.Fatalf("Add's reply resends what didn't change: %s", patch)
	}
	if got := s.contexts(); got["cart"] != joined["cart"]+1 || got["site"] != joined["site"] {
		t.Fatalf("Add: context calls %v, %v at the join", got, joined)
	}
	for _, c := range h.Calls() {
		if strings.Contains(js(c.State), "Shop") || strings.Contains(js(c.State), "count") {
			t.Fatalf("a variable reached the host's state: %+v", c)
		}
	}

	// a refresh naming no variable fails the event
	s.mu.Lock()
	s.refresh = []string{"crat"}
	s.mu.Unlock()
	send(t, ws, map[string]any{"type": "event", "ref": 4, "target": "c1:Add", "event": "click"})
	if m := must(t, ws); m.Error == "" {
		t.Fatalf("refresh crat: %+v", m)
	}
}

// The built-ins need no host: request's path, query and path parameters,
// page's title, component and route, and a CSRF token — over HTTP and
// live, with no context call.
func TestEngineContextBuiltins(t *testing.T) {
	base, _, s := startShop(t)
	code, page := get(t, base+"/b/7?tab=all")
	for _, want := range []string{`<p class="path">/b/7</p>`, `<p class="q">all</p>`, `<p class="id">7</p>`, `<p class="page">shop|Plain|/b/{id}</p>`, "<title>shop</title>"} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("GET /b/7: %d, no %s in %s", code, want, page)
		}
	}
	if strings.Contains(page, `name="csrf" value=""`) {
		t.Fatalf("no CSRF token: %s", page)
	}
	_, m := joinTrees(t, base, "/b/7?tab=all")
	if j := js(m); !strings.Contains(j, "/b/7") || !strings.Contains(j, `{id}`) {
		t.Fatalf("join: %s", j)
	}
	if got := s.contexts(); len(got) != 0 {
		t.Fatalf("the built-ins called the host: %v", got)
	}
}

// A manifest declaring variables needs the host's context cap.
func TestEngineContextNeedsCap(t *testing.T) {
	h, _ := newShopHost(t)
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)})
	}()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(contextManifest), "caps": []string{"layouts"}}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `the host didn't declare the "context" cap`) {
		t.Fatalf("ready: %#v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}


// failingShopHost answers the site variable's context call with an error,
// as the SDK answers when the app's processor raised.
type failingShopHost struct{ *shopHost }

func (f *failingShopHost) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	if req.Name == "site" {
		return host.ContextResult{}, &host.Error{Code: "internal", Message: "app.py:4: the context processor site raised"}
	}
	return f.shopHost.Context(ctx, req)
}

// startFailingShop starts the shop with the failing host serving its
// protocol socket.
func startFailingShop(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	_, s := newShopHost(t)
	f := &failingShopHost{shopHost: s}
	fh := &testHost{Fake: s.Fake, sock: filepath.Join(dir, "fail.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", fh.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, hostproto.Serve(f))
		t.Cleanup(func() { pc.Close() })
		fh.conn <- pc
	}()
	base, _, _, _ := startEngineReady(t, fh, Config{}, map[string]any{
		"manifest": json.RawMessage(contextManifest),
		"caps":     []string{"layouts", "context"},
	})
	return base
}

// A failing context processor is loud in development: the page's render
// fails with the host's located message instead of showing the variable
// empty with nothing but a console line (#218). Production keeps the
// empty value and the page serves.
func TestEngineContextFailureLoud(t *testing.T) {
	t.Run("development", func(t *testing.T) {
		t.Setenv("VUKA_DEV", "1")
		base := startFailingShop(t)
		code, page := get(t, base+"/")
		if code != 500 || !strings.Contains(page, "app.py:4") || !strings.Contains(page, "the template variable site") {
			t.Fatalf("GET /: %d %s", code, page)
		}
	})
	t.Run("production", func(t *testing.T) {
		t.Setenv("VUKA_DEV", "")
		t.Setenv("VUKA_ENV", "")
		base := startFailingShop(t)
		code, page := get(t, base+"/")
		if code != 200 || !strings.Contains(page, "<header></header>") {
			t.Fatalf("GET /: %d %s", code, page)
		}
	})
}
