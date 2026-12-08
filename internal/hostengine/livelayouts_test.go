package hostengine

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// Two pages in one live layout: a navigation from one to the other keeps the
// layout's instance (its state, its mount not run again) and mounts the page
// afresh; a page in no layout leaves it.
func liveLayoutManifest() json.RawMessage {
	page := func(name, text string) map[string]any {
		return map[string]any{
			"name":  name,
			"ir":    map[string]any{"s": []string{"<p>" + text + "</p>"}, "d": []any{}},
			"state": map[string]any{}, "events": []string{},
		}
	}
	m := map[string]any{
		"v": 0, "name": "shop",
		"layouts": []any{map[string]any{"name": "shell", "component": "layouts.Shell"}},
		"routes": []any{
			map[string]any{"path": "/a", "component": "A", "layouts": []string{"shell"}},
			map[string]any{"path": "/b", "component": "B", "layouts": []string{"shell"}},
			map[string]any{"path": "/c", "component": "C"},
		},
		"components": []any{
			page("A", "page a"), page("B", "page b"), page("C", "page c"),
			map[string]any{
				"name": "layouts.Shell", "embedded": true, "children": true,
				"ir": map[string]any{
					"s": []string{`<div class="shell"><b>`, `</b>`, `<button class="menu"`, `>menu</button></div>`},
					"d": []any{map[string]any{"t": "v", "p": []string{"opened"}, "esc": "text"}, map[string]any{"t": "children"}, map[string]any{"t": "send", "event": "Toggle"}},
				},
				"state":  map[string]any{"opened": map[string]any{"kind": "int"}},
				"events": []string{"Toggle"},
			},
		},
	}
	b, _ := json.Marshal(m)
	return b
}

func liveLayoutBehaviors() map[string]hosttest.Behavior {
	return map[string]hosttest.Behavior{
		"A": {}, "B": {}, "C": {},
		"layouts.Shell": {
			Mount: func(st map[string]any, _ string) (map[string]any, []string, error) {
				st["opened"] = float64(0)
				return st, nil, nil
			},
			Events: map[string]func(map[string]any, []any) (map[string]any, error){
				"Toggle": func(st map[string]any, _ []any) (map[string]any, error) {
					st["opened"] = float64(hosttest.Num(st["opened"]) + 1)
					return st, nil
				},
			},
		},
	}
}

func mountsOf(h *testHost, component string) int {
	n := 0
	for _, c := range h.CallsOf("mount") {
		if c.Component == component {
			n++
		}
	}
	return n
}

func TestLiveLayoutIsKeptAcrossNavigation(t *testing.T) {
	h := newTestHostOf(t, liveLayoutBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": liveLayoutManifest(), "caps": []string{"update"}})
	ws, page := join(t, base, "/a")
	if !strings.Contains(page, "page a") || !strings.Contains(page, `class="shell"`) {
		t.Fatalf("GET /a: %s", page)
	}
	shell := regexp.MustCompile(`data-vk-id="(c\d+)"[^>]*class="shell"`).FindStringSubmatch(page)
	if shell == nil {
		t.Fatalf("no layout instance in %s", page)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": shell[1] + ":Toggle", "event": "click"})
	if m := recvRaw(t, ws, 2); m["error"] != nil {
		t.Fatalf("Toggle: %s", js(m))
	}
	send(t, ws, map[string]any{"type": "navigate", "ref": 3, "url": "/b"})
	m := recvRaw(t, ws, 3)
	reply := js(m)
	if m["error"] != nil || m["redirect"] != nil || !strings.Contains(reply, "page b") {
		t.Fatalf("navigate to /b: %s", reply)
	}
	if n := mountsOf(h, "layouts.Shell"); n != 1 {
		t.Fatalf("the layout mounted %d times: a navigation to a page in it keeps it", n)
	}
	if n := mountsOf(h, "B"); n != 1 {
		t.Fatalf("the page mounted %d times: it mounts afresh", n)
	}
	if got := h.CallsOf("event"); len(got) != 1 {
		t.Fatalf("%d events", len(got))
	}
	// the layout's state kept: the next toggle starts from 1
	send(t, ws, map[string]any{"type": "event", "ref": 4, "target": shell[1] + ":Toggle", "event": "click"})
	recvRaw(t, ws, 4)
	evs := h.CallsOf("event")
	if got := js(evs[len(evs)-1].State); got != `{"opened":1}` {
		t.Fatalf("the second toggle was given %s: the layout's state is kept", got)
	}
	// a page in no layout: the layout goes
	send(t, ws, map[string]any{"type": "navigate", "ref": 5, "url": "/c"})
	if m := recvRaw(t, ws, 5); m["error"] != nil || !strings.Contains(js(m), "page c") {
		t.Fatalf("navigate to /c: %s", js(m))
	}
	if n := len(h.CallsOf("unmount")); n < 2 {
		t.Fatalf("%d unmounts: B's and the layout's", n)
	}
}
