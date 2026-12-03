package hostengine

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The ctx built-in (#217) end to end, over the real sockets: a page's
// markup reads the signed-in visitor — {ctx.user.name}, if ctx.user,
// ctx.can("perm") — from the identity the engine holds, with no host
// call; a cached page reading it is kept per visitor.

// whoIR shows the user's name or "anonymous", and "orders" to a user
// with orders.read; Inc counts.
const whoIR = `{"s":["<main>","","<p class=\"n\">","</p><button","></button></main>"],"d":[
  {"t":"if","c":["ctx","user"],"then":{"s":["<p class=\"who\">","</p>"],"d":[{"t":"v","p":["ctx","user","name"],"esc":"text"}]},"else":{"s":["<p class=\"anon\">anonymous</p>"],"d":[]}},
  {"t":"if","c":{"op":"can","args":[{"lit":"orders.read"}]},"then":{"s":["<b class=\"orders\">orders</b>"],"d":[]},"else":null},
  {"t":"v","p":["n"],"esc":"text"},{"t":"send","event":"Inc"}]}`

// ctxManifest is identityManifest's app with Who at /who (cached for a
// minute) and /who/live (not cached).
func ctxManifest(t *testing.T) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(identityManifest(t, defaultIdentity), &m); err != nil {
		t.Fatal(err)
	}
	var ir any
	if err := json.Unmarshal([]byte(whoIR), &ir); err != nil {
		t.Fatal(err)
	}
	m["components"] = append(m["components"].([]any), map[string]any{
		"name": "Who", "ir": ir, "state": map[string]any{"n": map[string]any{"kind": "int"}}, "events": []any{"Inc"},
	})
	m["routes"] = append(m["routes"].([]any),
		map[string]any{"path": "/who", "component": "Who", "cache": map[string]any{"ttl": 60}},
		map[string]any{"path": "/who/live", "component": "Who"},
	)
	b, _ := json.Marshal(m)
	return b
}

// startCtx serves ctxManifest's app from an idHost, with caps.
func startCtx(t *testing.T, caps ...string) (string, *idHost, *hostproto.Conn) {
	t.Helper()
	if caps == nil {
		caps = []string{"update", "guards", "layouts", "endpoints", "session", "identity"}
	}
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	behaviors := hosttest.LayoutBehaviors()
	behaviors["Who"] = hosttest.Behavior{Events: map[string]func(map[string]any, []any) (map[string]any, error){
		"Inc": func(st map[string]any, _ []any) (map[string]any, error) {
			st["n"] = hosttest.Num(st["n"]) + 1
			return st, nil
		},
	}}
	ih := &idHost{
		Guarded: hosttest.NewGuarded(behaviors, hosttest.LayoutGuards()),
		users: map[string]*testUser{
			"7": {name: "Ann", perms: []string{"orders.read"}},
			"8": {name: "Bob", roles: []string{"staff"}},
			"9": {name: "Cy", perms: []string{"orders.*"}},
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
	base, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": ctxManifest(t), "caps": caps})
	return base, ih, pc
}

func (h *idHost) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.seen[method])
}

// rawReply is the next message's JSON text.
func rawReply(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func holds(t *testing.T, what, body string, want, nope []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%s: no %s in %s", what, w, body)
		}
	}
	for _, n := range nope {
		if strings.Contains(body, n) {
			t.Errorf("%s: %s in %s", what, n, body)
		}
	}
}

// Anonymous, ctx.user is null and can false; signed in, the markup shows
// the user's record and their perms — a wildcard's too — with no context
// call (the host declares no context cap).
func TestCtxRender(t *testing.T) {
	base, _, _ := startCtx(t)
	anon := newBrowser(t, base)
	_, body := anon.do("GET", "/who/live")
	holds(t, "anonymous", body, []string{`<p class="anon">anonymous</p>`}, []string{`class="who"`, `class="orders"`})

	ann := newBrowser(t, base)
	ann.do("POST", "/signin?u=7")
	_, body = ann.do("GET", "/who/live")
	holds(t, "Ann", body, []string{`<p class="who">Ann</p>`, `<b class="orders">orders</b>`}, []string{"anonymous"})

	bob := newBrowser(t, base)
	bob.do("POST", "/signin?u=8")
	_, body = bob.do("GET", "/who/live")
	holds(t, "Bob", body, []string{`<p class="who">Bob</p>`}, []string{`class="orders"`})

	cy := newBrowser(t, base)
	cy.do("POST", "/signin?u=9")
	_, body = cy.do("GET", "/who/live")
	holds(t, "Cy (orders.*)", body, []string{`<p class="who">Cy</p>`, `<b class="orders">orders</b>`}, nil)
}

// Without the identity cap every visitor is anonymous: ctx.user null.
func TestCtxNoIdentity(t *testing.T) {
	var m map[string]any
	json.Unmarshal(ctxManifest(t), &m)
	delete(m, "identity")
	var routes []any
	for _, r := range m["routes"].([]any) {
		delete(r.(map[string]any), "auth")
		routes = append(routes, r)
	}
	m["routes"] = routes
	var eps []any
	for _, e := range m["endpoints"].([]any) {
		delete(e.(map[string]any), "auth")
		eps = append(eps, e)
	}
	m["endpoints"] = eps
	b, _ := json.Marshal(m)
	behaviors := hosttest.LayoutBehaviors()
	behaviors["Who"] = hosttest.Behavior{}
	h := newTestHostOf(t, behaviors)
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(b), "caps": []string{"update", "guards", "layouts", "endpoints", "session"}})
	_, body := newBrowser(t, base).do("GET", "/who/live")
	holds(t, "no identity", body, []string{"anonymous"}, []string{`class="orders"`})
}

// A cached page reading ctx is kept per visitor: each visitor's first
// load mounts once, their later loads none, and no visitor sees another's
// name — the anonymous one included.
func TestCtxCachedPerVisitor(t *testing.T) {
	base, h, _ := startCtx(t)
	ann, bob, anon := newBrowser(t, base), newBrowser(t, base), newBrowser(t, base)
	ann.do("POST", "/signin?u=7")
	bob.do("POST", "/signin?u=8")
	anon.do("GET", "/me")

	mounts := h.count("mount")
	for i := range 2 {
		_, body := ann.do("GET", "/who")
		holds(t, "Ann", body, []string{`<p class="who">Ann</p>`, "orders"}, []string{"Bob", "anonymous"})
		_, body = bob.do("GET", "/who")
		holds(t, "Bob", body, []string{`<p class="who">Bob</p>`}, []string{"Ann", "anonymous", `class="orders"`})
		_, body = anon.do("GET", "/who")
		holds(t, "anonymous", body, []string{"anonymous"}, []string{"Ann", "Bob"})
		if got := h.count("mount") - mounts; got != 3 {
			t.Fatalf("round %d: %d mounts, want 3 (one per visitor, then cached)", i, got)
		}
	}
}

// A live page's ctx is its connection's identity: refresh_user shows the
// user's new record and perms at the page's next event, and a sign-out
// closes the page, whose reload is anonymous.
func TestCtxLive(t *testing.T) {
	base, h, pc := startCtx(t)
	a := newBrowser(t, base)
	a.do("POST", "/signin?u=8")
	ws, html := a.join("/who/live")
	holds(t, "the join", html, []string{`<p class="who">Bob</p>`}, []string{`class="orders"`})

	h.setUser("8", &testUser{name: "Bobby", perms: []string{"orders.read"}})
	if err := pc.Call(context.Background(), "refresh_user", host.RefreshUserRequest{ID: "8"}, nil); err != nil {
		t.Fatal(err)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	holds(t, "after refresh_user", rawReply(t, ws), []string{"Bobby", "orders"}, nil)

	a.do("POST", "/signout")
	if s := closed(t, ws); s != 4001 {
		t.Fatalf("the signed-out page: %d", s)
	}
	_, body := a.do("GET", "/who/live")
	holds(t, "the reload", body, []string{"anonymous"}, []string{"Bob"})
}
