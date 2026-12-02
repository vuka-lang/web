package hostengine

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The update call and resubscribing on a result (#156), over the real
// socket: a host declaring the caps keeps its pages across patches to
// other URLs of their routes and moves them between topics by its
// results; a host declaring none gets protocol v0's behaviour.

// feedHost runs the test app with a feed whose topic follows its room
// (as an SDK expands subscribe="feed:{room}") and whose update notes
// the URL.
func feedBehaviors() map[string]hosttest.Behavior {
	bs := hosttest.Behaviors()
	feed := bs["Feed"]
	feed.Mount = func(st map[string]any, _ string) (map[string]any, []string, error) {
		st["items"] = []any{}
		return st, []string{"feed:" + st["room"].(string)}, nil
	}
	feed.Topics = func(st map[string]any) []string { return []string{"feed:" + st["room"].(string)} }
	bs["Feed"] = feed
	counter := bs["Counter"]
	counter.Topics = func(st map[string]any) []string {
		if tone, _ := st["tone"].(string); tone != "" {
			return []string{"counts", "tone:" + tone}
		}
		return []string{"counts"}
	}
	bs["Counter"] = counter
	return bs
}

func navigate(t *testing.T, ws *websocket.Conn, ref int, url string) live.ServerMessage {
	t.Helper()
	send(t, ws, map[string]any{"type": "navigate", "ref": ref, "url": url, "patch": true})
	for {
		m := must(t, ws)
		if m.Ref == ref {
			return m
		}
	}
}

func publish(t *testing.T, hc *hostproto.Conn, topic string, data any) {
	t.Helper()
	if err := hc.Call(context.Background(), "publish", map[string]any{"topic": topic, "data": data}, nil); err != nil {
		t.Fatal(err)
	}
}

func methodsOf(h *testHost) string {
	var ms []string
	for _, c := range h.Calls() {
		ms = append(ms, c.Method)
	}
	return strings.Join(ms, ",")
}

func TestEngineUpdate(t *testing.T) {
	h := newTestHostOf(t, feedBehaviors())
	base, hc, _, ready := startEngineReady(t, h, Config{Manifest: manifestFile(t)}, map[string]any{"caps": []string{"update", "resubscribe", "later"}})
	if !reflect.DeepEqual(ready.Caps, []string{"update", "resubscribe"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	ws, _ := join(t, base, "/feed/a")
	session := h.CallsOf("mount")[0].Session
	publish(t, hc, "feed:a", map[string]any{"op": "add", "id": 1, "text": "kept"})
	if m := must(t, ws); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "<span>kept</span>") {
		t.Fatalf("feed:a: %+v", m)
	}

	// a patch to another room: one update call, the state kept, the room
	// bound from the new path — no unmount, no mount
	h.Reset()
	m := navigate(t, ws, 2, "/feed/b?x=1")
	if m.Type != live.PatchMsg || m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "<h2>b</h2>") || !strings.Contains(m.Updates[0].HTML, "<span>kept</span>") {
		t.Fatalf("patch: %+v", m)
	}
	if got := methodsOf(h); got != "update" {
		t.Fatalf("calls %s", got)
	}
	u := h.CallsOf("update")[0]
	if u.Session != session || u.Component != "Feed" || u.URL != "/feed/b?x=1" || !reflect.DeepEqual(u.Params, map[string]string{"room": "b"}) ||
		js(u.State) != `{"items":[{"id":1,"tags":null,"text":"kept"}],"room":"b"}` {
		t.Fatalf("update: %+v", u)
	}

	// the update's result moved the page from feed:a to feed:b
	publish(t, hc, "feed:a", map[string]any{"op": "add", "id": 2, "text": "old room"})
	publish(t, hc, "feed:b", map[string]any{"op": "add", "id": 3, "text": "new room"})
	m = must(t, ws)
	if len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "<span>new room</span>") || strings.Contains(m.Updates[0].HTML, "old room") {
		t.Fatalf("after the move: %+v", m)
	}
	if infos := h.CallsOf("info"); len(infos) != 1 || infos[0].Topic != "feed:b" {
		t.Fatalf("infos %+v", infos)
	}

	// an event's result resubscribes too
	cws, html := join(t, base, "/")
	id := instanceID(t, html)
	send(t, cws, map[string]any{"type": "event", "ref": 2, "target": id + ":SetTone", "event": "click", "args": []any{"warm"}})
	if m := must(t, cws); m.Error != "" {
		t.Fatalf("SetTone: %+v", m)
	}
	publish(t, hc, "tone:warm", 5)
	if m := must(t, cws); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="count">5</p>`) {
		t.Fatalf("tone:warm: %+v", m)
	}
}

// A host declaring no caps (protocol v0): a patch to another URL of the
// route mounts afresh, the old instance unmounted, and the topics its
// results list are ignored — those of its mount stay.
func TestEngineV0HostRemounts(t *testing.T) {
	h := newTestHostOf(t, feedBehaviors())
	base, hc, _, ready := startEngineReady(t, h, Config{Manifest: manifestFile(t)}, map[string]any{})
	if ready.Caps == nil || len(ready.Caps) != 0 {
		t.Fatalf("ready's caps %#v", ready.Caps)
	}
	ws, _ := join(t, base, "/feed/a")
	first := h.CallsOf("mount")[0].Session
	h.Reset()
	m := navigate(t, ws, 2, "/feed/b")
	if m.Type != live.PatchMsg || m.Error != "" {
		t.Fatalf("patch: %+v", m)
	}
	waitFor(t, "the old instance's unmount", func() bool { return len(h.CallsOf("unmount")) == 1 })
	if n := len(h.CallsOf("update")); n != 0 {
		t.Fatalf("%d updates", n)
	}
	mounts := h.CallsOf("mount")
	if len(mounts) != 1 || mounts[0].Session == first || js(mounts[0].State) != `{"room":"b"}` || h.CallsOf("unmount")[0].Session != first {
		t.Fatalf("calls %+v", h.Calls())
	}

	// an event result's topics are dropped: the counter stays on counts
	cws, html := join(t, base, "/")
	id := instanceID(t, html)
	send(t, cws, map[string]any{"type": "event", "ref": 2, "target": id + ":SetTone", "event": "click", "args": []any{"warm"}})
	if m := must(t, cws); m.Error != "" {
		t.Fatalf("SetTone: %+v", m)
	}
	publish(t, hc, "tone:warm", 5)
	if m, err := recv(cws, 200*time.Millisecond); err == nil {
		t.Fatalf("a v0 host's result resubscribed the page: %+v", m)
	}
}
