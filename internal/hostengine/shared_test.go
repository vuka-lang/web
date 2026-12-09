package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

const sharedManifest = `{
  "v": 0,
  "name": "app",
  "routes": [{"path": "/", "component": "Page"}],
  "components": [{
    "name": "Page",
    "ir": {"s": ["<main><h1>", "</h1>", "</main>"], "d": [
      {"t": "v", "p": ["title"], "esc": "text"},
      {"t": "call", "component": "Ticker", "args": {}, "children": null}]},
    "state": {"title": {"kind": "string"}},
    "events": []
  }, {
    "name": "Ticker",
    "embedded": true,
    "shared": true,
    "ir": {"s": ["<b class=\"price\">", "</b>"], "d": [{"t": "v", "p": ["price"], "esc": "text"}]},
    "state": {"price": {"kind": "int"}},
    "events": []
  }]
}`

func sharedBehaviors() map[string]hosttest.Behavior {
	return map[string]hosttest.Behavior{
		"Page": {Mount: func(map[string]any, string) (map[string]any, []string, error) {
			return map[string]any{"title": "Prices"}, nil, nil
		}},
		"Ticker": {
			Mount: func(map[string]any, string) (map[string]any, []string, error) {
				return map[string]any{"price": 1}, nil, nil
			},
			Info: func(st map[string]any, _ string, data any) (map[string]any, error) {
				st["price"] = data
				return st, nil
			},
		},
	}
}

// A broadcast to a shared component reaches the host once, as one info
// call to the component's one instance, and every page showing it gets the
// same frame.
func TestEngineSharedBroadcast(t *testing.T) {
	h := newTestHostOf(t, sharedBehaviors())
	base, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(sharedManifest), "caps": []string{"shared"}})
	var pages []*websocket.Conn
	for range 5 {
		ws, m := joinTrees(t, base, "/")
		if !strings.Contains(js(m.Trees), "price") && !strings.Contains(js(m.Trees), "1") {
			t.Fatalf("join: %s", js(m.Trees))
		}
		pages = append(pages, ws)
	}
	if n := len(h.CallsOf("mount")); n != 6 {
		t.Fatalf("%d mounts for five pages and one shared instance, want 6", n)
	}
	h.Reset()
	if err := pc.Call(context.Background(), "publish", map[string]any{"shared": "Ticker", "data": 9}, nil); err != nil {
		t.Fatal(err)
	}
	var first string
	for i, ws := range pages {
		m := must(t, ws)
		if m.Type != live.PatchMsg || !strings.Contains(js(m.Trees), "9") {
			t.Fatalf("page %d: %s", i, js(m))
		}
		if i == 0 {
			first = js(m)
		} else if js(m) != first {
			t.Fatalf("page %d got another frame:\n%s\n%s", i, js(m), first)
		}
	}
	infos := h.CallsOf("info")
	if len(infos) != 1 || infos[0].Component != "Ticker" || infos[0].Topic != "Ticker" || infos[0].Data != float64(9) || js(infos[0].State) != `{"price":1}` {
		t.Fatalf("info calls: %+v", infos)
	}
}

func TestEngineSharedPublishRefusals(t *testing.T) {
	h := newTestHostOf(t, sharedBehaviors())
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(sharedManifest), "caps": []string{"shared"}})
	for _, c := range []struct {
		params map[string]any
		code   string
	}{
		{map[string]any{"shared": "Page"}, "unknown_component"},
		{map[string]any{"shared": "Nope"}, "unknown_component"},
		{map[string]any{"shared": "Ticker", "topic": "t"}, "bad_params"},
	} {
		err := pc.Call(context.Background(), "publish", c.params, nil)
		var he *host.Error
		if !errors.As(err, &he) || he.Code != c.code {
			t.Errorf("%v: %v, want %s", c.params, err, c.code)
		}
	}
}

func TestEngineSharedNeedsCap(t *testing.T) {
	h := newTestHostOf(t, sharedBehaviors())
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(sharedManifest)}, nil)
	if err == nil || !strings.Contains(err.Error(), `component Ticker is shared, and the host didn't declare the "shared" cap`) {
		t.Fatalf("ready without the cap: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}

func TestSharedTopicMatchesTheTransport(t *testing.T) {
	if got := host.SharedTopic("Ticker"); got != "\x00shared:host:Ticker" {
		t.Fatalf("%q", got)
	}
}

// A broadcast to a shared component reaches the other engines through the
// relay: each engine's host is told once, and its pages get the frame.
func TestReplicasSharedBroadcast(t *testing.T) {
	relay := relayURL(t)
	start := func() (string, *testHost, *hostproto.Conn) {
		h := newTestHostOf(t, sharedBehaviors())
		base, pc, _, _ := startEngineReady(t, h, Config{Relay: relay, LiveKey: testLiveKey}, map[string]any{"manifest": json.RawMessage(sharedManifest), "caps": []string{"shared"}})
		return base, h, pc
	}
	baseA, hA, pcA := start()
	baseB, hB, _ := start()
	wsA, _ := joinTrees(t, baseA, "/")
	wsB, _ := joinTrees(t, baseB, "/")
	hA.Reset()
	hB.Reset()
	if err := pcA.Call(context.Background(), "publish", map[string]any{"shared": "Ticker", "data": 4}, nil); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]*websocket.Conn{"a": wsA, "b": wsB} {
		if m := must(t, ws); m.Type != live.PatchMsg || !strings.Contains(js(m.Trees), "4") {
			t.Fatalf("%s's page: %s", name, js(m))
		}
	}
	for name, h := range map[string]*testHost{"a": hA, "b": hB} {
		if n := len(h.CallsOf("info")); n != 1 {
			t.Fatalf("%s's host got %d info calls", name, n)
		}
	}
}

// Stopping the engine unmounts the shared instance in the host, so stop
// doesn't wait out its deadline for it.
func TestEngineSharedStopUnmounts(t *testing.T) {
	h := newTestHostOf(t, sharedBehaviors())
	base, pc, done, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(sharedManifest), "caps": []string{"shared"}})
	ws, _ := joinTrees(t, base, "/")
	go recv(ws, 15*time.Second) // a browser answers the close handshake at once
	h.Reset()
	start := time.Now()
	if err := pc.Call(context.Background(), "stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("stop took %s", d)
	}
	var comps []string
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && len(comps) < 2; time.Sleep(20 * time.Millisecond) {
		comps = comps[:0]
		for _, c := range h.CallsOf("unmount") {
			comps = append(comps, c.Component)
		}
	}
	if len(comps) != 2 || !slices.Contains(comps, "Ticker") {
		t.Fatalf("unmounts: %v, want the page's and the shared instance's; calls %+v", comps, h.Calls())
	}
}
