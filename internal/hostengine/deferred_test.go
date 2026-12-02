package hostengine

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Deferred groups (#185) over the real socket: the page's response shows
// the fallbacks at once, whatever its groups take; after the join the
// groups loading at mount are each one load call, made at once, each
// result patched in as it arrives; a group loading when seen waits for the
// browser to report its fallback in view; a failed load shows its error
// where its content would be.

const dashManifest = `{
  "v": 0, "name": "dash",
  "routes": [{"path": "/", "component": "Dash"}],
  "components": [{
    "name": "Dash",
    "events": ["Ping"],
    "state": {"title": {"kind": "string"}, "pings": {"kind": "int"}, "orders": {"kind": "any"}, "total": {"kind": "int"},
              "stats": {"kind": "string"}, "comments": {"kind": "string"}, "alerts": {"kind": "string"}},
    "deferred": {"orders": {"fields": ["orders", "total"]},
                 "stats": {"fields": ["stats"]},
                 "alerts": {"fields": ["alerts"]},
                 "comments": {"fields": ["comments"], "when": "visible"}},
    "ir": {"s": ["<main><h1>", " ", "</h1><button class=\"ping\"", ">ping</button>", "", "", "", "</main>"], "d": [
      {"t": "v", "p": ["title"], "esc": "text"},
      {"t": "v", "p": ["pings"], "esc": "text"},
      {"t": "send", "event": "Ping"},
      {"t": "await", "groups": ["orders"], "delay": 0,
       "fallback": {"s": ["<p class=\"wait\">loading orders</p>"], "d": []},
       "then": {"s": ["<ul class=\"orders\">", "</ul><p class=\"total\">", "</p>"], "d": [
         {"t": "for", "over": ["orders"], "as": "o", "tree": {"s": ["<li>", "</li>"], "d": [{"t": "v", "p": ["o"], "esc": "text"}]}},
         {"t": "v", "p": ["total"], "esc": "text"}]}},
      {"t": "await", "fields": ["stats"], "delay": 0,
       "fallback": {"s": ["<p class=\"wait\">loading stats</p>"], "d": []},
       "then": {"s": ["<p class=\"stats\">", "</p>"], "d": [{"t": "v", "p": ["stats"], "esc": "text"}]}},
      {"t": "await", "groups": ["alerts"], "delay": 0,
       "fallback": {"s": ["<p class=\"wait\">loading alerts</p>"], "d": []},
       "error": {"s": ["<p role=\"alert\">", "</p>"], "d": [{"t": "v", "p": ["err"], "esc": "text"}]}, "let": "err",
       "then": {"s": ["<p class=\"alerts\">", "</p>"], "d": [{"t": "v", "p": ["alerts"], "esc": "text"}]}},
      {"t": "await", "groups": ["comments"], "delay": 0,
       "fallback": {"s": ["<div class=\"c-wait\">comments…</div>"], "d": []},
       "then": {"s": ["<p class=\"comments\">", "</p>"], "d": [{"t": "v", "p": ["comments"], "esc": "text"}]}}
    ]}
  }]
}`

type loadSpan struct {
	group      string
	start, end time.Time
}

// deferHost is a test host whose Dash answers load: each group sleeps
// for its time, then sets its fields; alerts fails.
type deferHost struct {
	*hosttest.Fake
	sleep map[string]time.Duration

	mu    sync.Mutex
	loads []loadSpan
}

func (h *deferHost) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	start := time.Now()
	select {
	case <-time.After(h.sleep[req.Group]):
	case <-ctx.Done():
		return host.StateResult{}, ctx.Err()
	}
	st := maps.Clone(req.State)
	var err error
	switch req.Group {
	case "orders":
		st["orders"], st["total"] = []any{"A-1", "A-2"}, 2
		st["title"] = "the loader's" // not the group's: the engine drops it
	case "stats":
		st["stats"] = "3 open"
	case "comments":
		st["comments"] = "first!"
	case "alerts":
		err = &host.Error{Code: "unavailable", Message: "alerts are down"}
	}
	h.mu.Lock()
	h.loads = append(h.loads, loadSpan{req.Group, start, time.Now()})
	h.mu.Unlock()
	return host.StateResult{State: st}, err
}

func (h *deferHost) spans() []loadSpan {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]loadSpan(nil), h.loads...)
}

func newDeferHost(t *testing.T, sleep map[string]time.Duration) (*testHost, *deferHost) {
	t.Helper()
	dh := &deferHost{Fake: hosttest.NewFake(map[string]hosttest.Behavior{"Dash": {
		Mount: func(st map[string]any, _ string) (map[string]any, []string, error) {
			st["title"], st["pings"] = "Orders", 0
			return st, nil, nil
		},
		Events: map[string]func(map[string]any, []any) (map[string]any, error){
			"Ping": func(st map[string]any, _ []any) (map[string]any, error) {
				st["pings"] = st["pings"].(float64) + 1
				return st, nil
			},
		},
	}}), sleep: sleep}
	dir, err := os.MkdirTemp("", "vkd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{Fake: dh.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(dh))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, dh
}

func dashManifestFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(dashManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// patchesUntil reads the socket's messages until every want is in the
// page's patches, returning the patches' HTML in order.
func patchesUntil(t *testing.T, read func() live.ServerMessage, want ...string) string {
	t.Helper()
	var all strings.Builder
	for {
		m := read()
		for _, u := range m.Updates {
			all.WriteString(u.HTML)
			all.WriteString("\n")
		}
		done := true
		for _, w := range want {
			if !strings.Contains(all.String(), w) {
				done = false
			}
		}
		if done {
			return all.String()
		}
	}
}

func TestEngineDeferred(t *testing.T) {
	const slow = 600 * time.Millisecond
	h, dh := newDeferHost(t, map[string]time.Duration{"orders": slow, "stats": slow, "alerts": 50 * time.Millisecond})
	base, _, _, ready := startEngineReady(t, h, Config{Manifest: dashManifestFile(t)}, map[string]any{"caps": []string{"deferred"}})
	if js(ready.Caps) != `["deferred"]` {
		t.Fatalf("ready's caps %v", ready.Caps)
	}

	// the page's response: at once, each group's fallback in its place —
	// the one loading when seen marked for the browser to watch
	start := time.Now()
	code, page := get(t, base+"/")
	pageTook := time.Since(start)
	if code != 200 || pageTook > slow/2 {
		t.Fatalf("the page took %v (%d)", pageTook, code)
	}
	for _, want := range []string{"<h1>Orders 0</h1>", "loading orders", "loading stats", "loading alerts", `<div data-vk-seen="comments" class="c-wait">comments…</div>`} {
		if !strings.Contains(page, want) {
			t.Fatalf("the page lacks %s:\n%s", want, page)
		}
	}
	if n := len(dh.CallsOf("mount")); n != 1 || len(dh.spans()) != 0 {
		t.Fatalf("before the join: %d mounts, loads %v", n, dh.spans())
	}

	ws, joined := join(t, base, "/")
	joinedAt := time.Now()
	if !strings.Contains(joined, "loading orders") {
		t.Fatalf("join: %s", joined)
	}
	id := instanceID(t, joined)
	// an event while the groups load is answered at once
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Ping", "event": "click"})
	read := func() live.ServerMessage {
		m := must(t, ws)
		if m.Error != "" || m.Type == live.Error {
			t.Fatalf("socket: %+v", m)
		}
		return m
	}
	m := read()
	for m.Ref != 2 {
		m = read() // alerts may fail first
	}
	if time.Since(joinedAt) > slow/2 || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "<h1>Orders 1</h1>") {
		t.Fatalf("the event waited for the loads: %v %+v", time.Since(joinedAt), m)
	}
	all := patchesUntil(t, read, `<li>A-1</li><li>A-2</li>`, `<p class="total">2</p>`, `<p class="stats">3 open</p>`, `<p role="alert">alerts are down</p>`)
	loadsTook := time.Since(joinedAt)
	if loadsTook > slow+slow/2 {
		t.Fatalf("two %v loads took %v after the join: not concurrent", slow, loadsTook)
	}
	t.Logf("page response %v; both %v groups patched %v after the join", pageTook, slow, loadsTook)
	if strings.Contains(all, "the loader's") || !strings.Contains(all, "<h1>Orders 1</h1>") {
		t.Fatalf("a field outside its group was taken, or the event lost:\n%s", all)
	}
	spans := map[string]loadSpan{}
	for _, s := range dh.spans() {
		spans[s.group] = s
	}
	o, s := spans["orders"], spans["stats"]
	if o.start.IsZero() || s.start.IsZero() || !(o.start.Before(s.end) && s.start.Before(o.end)) {
		t.Fatalf("orders and stats didn't overlap: %+v", spans)
	}
	if _, ok := spans["comments"]; ok {
		t.Fatalf("comments loaded before it was seen")
	}

	// the browser reports the comments' fallback in view: it loads, once
	send(t, ws, map[string]any{"type": "loads", "groups": []string{"comments"}})
	send(t, ws, map[string]any{"type": "loads", "groups": []string{"comments"}})
	patchesUntil(t, read, `<p class="comments">first!</p>`)
	if _, err := recv(ws, 200*time.Millisecond); err == nil {
		t.Fatal("a second report loaded the group again")
	}
	n := 0
	for _, s := range dh.spans() {
		if s.group == "comments" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("comments loaded %d times", n)
	}
}

// A manifest deferring groups needs a host declaring the deferred cap.
func TestEngineDeferredNeedsCap(t *testing.T) {
	h, _ := newDeferHost(t, nil)
	cfg := Config{Manifest: dashManifestFile(t), HostSock: h.sock, Addr: "127.0.0.1:0"}
	cfg.Log = log.New(io.Discard, "", 0)
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	var res json.RawMessage
	err := pc.Call(context.Background(), "ready", map[string]any{}, &res)
	if err == nil || !strings.Contains(err.Error(), `didn't declare the "deferred" cap`) {
		t.Fatalf("ready without the cap: %v %s", err, res)
	}
	pc.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the engine didn't end")
	}
}

// With the session cap the load call passes the engine's visitor bridge.
func TestEngineDeferredSession(t *testing.T) {
	h, dh := newDeferHost(t, map[string]time.Duration{"orders": 10 * time.Millisecond, "stats": 10 * time.Millisecond, "alerts": 10 * time.Millisecond})
	base, _, _, _ := startEngineReady(t, h, Config{Manifest: dashManifestFile(t)}, map[string]any{"caps": []string{"deferred", "session"}})
	join(t, base, "/")
	deadline := time.Now().Add(5 * time.Second)
	for len(dh.spans()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no load reached the host")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
