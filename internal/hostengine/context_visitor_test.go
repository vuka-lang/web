package hostengine

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Template variables with flash messages and sessions: a layout reads the
// engine's messages and the visitor's personal cart, an event's one reply
// carries its flash and the refreshed cart, and two browsers' carts — the
// context call given each one's visitor — stay apart.

const cartManifest = `{"v":0,"name":"carts",
 "routes":[{"path":"/","component":"Home","layouts":["site"]}],
 "context":[{"name":"cart","fields":["count"],"personal":true}],
 "layouts":[{"name":"site","ir":{"s":["<div><ul class=\"flash\">","</ul><span class=\"cart\">","</span>","</div>"],"d":[
   {"t":"for","over":["messages"],"as":"m","tree":{"s":["<li>","</li>"],"d":[{"t":"v","p":["m","text"],"esc":"text"}]}},
   {"t":"v","p":["cart","count"],"esc":"text"},{"t":"slot"}]}}],
 "components":[
  {"name":"Home","ir":{"s":["<main><button","></button></main>"],"d":[{"t":"send","event":"Add"}]},
   "state":{},"events":["Add"]}]}`

// cartHost keeps a cart per visitor: Add puts an item in the caller's,
// flashes and refreshes cart; context answers the caller's count.
type cartHost struct {
	*hosttest.Fake
	mu    sync.Mutex
	carts map[string]int
	seen  []string // the visitor ids context calls carried
}

func (c *cartHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	res, err := c.Fake.Event(ctx, req)
	if err != nil || req.Event != "Add" {
		return res, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.Visitor == nil {
		return host.StateResult{}, &host.Error{Code: "no_visitor", Message: "an event without its visitor"}
	}
	c.carts[req.Visitor.ID]++
	res.Flash = []host.Flash{{Level: "success", Text: "Added"}}
	res.Refresh = []string{"cart"}
	return res, nil
}

func (c *cartHost) Context(_ context.Context, req host.ContextRequest) (host.ContextResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if req.Visitor == nil {
		return host.ContextResult{}, &host.Error{Code: "no_visitor", Message: "a context call without its visitor"}
	}
	c.seen = append(c.seen, req.Visitor.ID)
	return host.ContextResult{Values: map[string]any{"count": c.carts[req.Visitor.ID]}}, nil
}

func startCarts(t *testing.T) (string, *cartHost) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	c := &cartHost{Fake: hosttest.NewFake(map[string]hosttest.Behavior{
		"Home": {Events: map[string]func(map[string]any, []any) (map[string]any, error){
			"Add": func(st map[string]any, _ []any) (map[string]any, error) { return map[string]any{}, nil },
		}},
	}), carts: map[string]int{}}
	h := &testHost{Fake: c.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(conn, hostproto.Serve(c))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{
		"manifest": json.RawMessage(cartManifest),
		"caps":     []string{"layouts", "context", "flash", "session"},
	})
	return base, c
}

func TestEngineContextMessagesAndVisitor(t *testing.T) {
	base, c := startCarts(t)
	a, b := newBrowser(t, base), newBrowser(t, base)

	ws, html := a.join("/")
	if !strings.Contains(html, `<span class="cart">0</span>`) {
		t.Fatalf("a's join: %s", html)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": "c1:Add", "event": "click"})
	m := must(t, ws)
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "<li>Added</li>") || !strings.Contains(m.Updates[0].HTML, `<span class="cart">1</span>`) {
		t.Fatalf("Add: one reply with the flash and the refreshed cart: %s", js(m))
	}

	if _, page := b.do("GET", "/"); !strings.Contains(page, `<span class="cart">0</span>`) || strings.Contains(page, "Added") {
		t.Fatalf("b's page shows a's cart or flash: %s", page)
	}
	if _, page := a.do("GET", "/"); !strings.Contains(page, `<span class="cart">1</span>`) {
		t.Fatalf("a's next page: %s", page)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	ids := map[string]bool{}
	for _, id := range c.seen {
		if id == "" {
			t.Fatalf("a context call with no visitor id: %v", c.seen)
		}
		ids[id] = true
	}
	if len(ids) != 2 {
		t.Fatalf("the context calls' visitors: %v, want a's and b's", c.seen)
	}
}
