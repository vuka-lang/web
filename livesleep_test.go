package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/web/v2/internal/liveproto"
)

// nativeV2 makes v2 joins in this test the live runtime's own, as they are in
// an app, not livetree's stand-in the other tests speak v2 with.
func nativeV2(t *testing.T) {
	t.Helper()
	old := liveproto.V2
	liveproto.V2 = nil
	t.Cleanup(func() { liveproto.V2 = old })
}

const sleepAfter = 30 * time.Millisecond

func sleepServer(t *testing.T, opts ...Option) (*App, *httptest.Server) {
	t.Helper()
	nativeV2(t)
	app := liveApp(append([]Option{LiveHibernateAfter(sleepAfter)}, opts...)...)
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	return app, srv
}

func joinNative(t *testing.T, srv *httptest.Server, path string) *websocket.Conn {
	t.Helper()
	_, tok := pageToken(t, srv, path)
	if tok == "" {
		t.Fatalf("%s: not a live page", path)
	}
	c, err := dial(t, srv, tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, map[string]any{"type": "join", "ref": 1, "v": 2})
	if m, raw := recv2(t, c); m.Type != "render" || m.V != 2 {
		t.Fatalf("join: %s", raw)
	}
	return c
}

func waitSleeping(t *testing.T, app *App, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for app.LiveSleeping() != n {
		if time.Now().After(deadline) {
			slept, woke, refused, failed := app.LiveSleepStats()
			t.Fatalf("%d pages asleep, want %d (slept %d, woke %d, refused %d, failed %d)", app.LiveSleeping(), n, slept, woke, refused, failed)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSleepingPageAnswersItsNextEvent(t *testing.T) {
	app, srv := sleepServer(t)
	c := joinNative(t, srv, "/two")
	for i, want := range []string{"b11", "b12", "b13"} {
		waitSleeping(t, app, 1)
		if n := app.LiveSleepBytes(); n <= 0 || n > 2048 {
			t.Fatalf("a page asleep holds %d bytes of session", n)
		}
		send(t, c, map[string]any{"type": "event", "ref": 10 + i, "target": "c2:0", "event": "click"})
		m, raw := recv2(t, c)
		if m.Type != "patch" || m.Ref != 10+i || len(m.Trees) != 1 || m.Trees[0].ID != "c2" || m.Trees[0].Full || !strings.Contains(raw, want) {
			t.Fatalf("event %d after sleeping: %s", i, raw)
		}
		if app.LiveSleeping() != 0 || app.LiveSleepBytes() != 0 {
			t.Fatalf("a page that answered an event is asleep still: %d pages, %d bytes", app.LiveSleeping(), app.LiveSleepBytes())
		}
	}
	slept, woke, refused, failed := app.LiveSleepStats()
	if slept < 3 || woke != slept || refused != 0 || failed != 0 {
		t.Fatalf("slept %d, woke %d, refused %d, failed %d", slept, woke, refused, failed)
	}
}

func TestSleepingPageReceivesABroadcastExactly(t *testing.T) {
	app, srv := sleepServer(t)
	awake := joinNative(t, srv, "/chat/go")
	sleeper := joinNative(t, srv, "/chat/go")
	waitSleeping(t, app, 2)
	// the page that is awake sends: both are reached, the sleeping one is
	// woken and its component hears the message
	if err := app.Broadcast(context.Background(), "room:go", said{"one"}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*websocket.Conn{"awake": awake, "slept": sleeper} {
		if m, raw := recv2(t, c); m.Type != "patch" || !strings.Contains(raw, "one") {
			t.Fatalf("%s: broadcast: %s", name, raw)
		}
	}
	// a second one, to the page that slept and woke, and a third after it
	// slept again: nothing is lost, nothing repeated
	waitSleeping(t, app, 2)
	for _, text := range []string{"two", "three"} {
		if err := app.Broadcast(context.Background(), "room:go", said{text}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []*websocket.Conn{awake, sleeper} {
			if _, raw := recv2(t, c); !strings.Contains(raw, text) {
				t.Fatalf("broadcast %s: %s", text, raw)
			}
		}
		waitSleeping(t, app, 2)
	}
	// and the log it kept is the whole of them
	send(t, sleeper, map[string]any{"type": "event", "ref": 5, "target": "c1:0", "event": "submit", "form": map[string][]string{"text": {"four"}}})
	var saw string
	for range 2 {
		_, raw := recv2(t, sleeper)
		saw += raw
	}
	if !strings.Contains(saw, "one|two|three|four") {
		t.Fatalf("the sleeping page's log is not whole: %s", saw)
	}
}

func TestSleepingPageNavigates(t *testing.T) {
	app, srv := sleepServer(t)
	c := joinNative(t, srv, "/counter")
	waitSleeping(t, app, 1)
	send(t, c, map[string]any{"type": "navigate", "ref": 7, "url": "/two"})
	m, raw := recv2(t, c)
	if m.Type != "patch" || m.Ref != 7 || !strings.Contains(raw, `"token"`) {
		t.Fatalf("navigation of a page asleep: %s", raw)
	}
	waitSleeping(t, app, 1)
	send(t, c, map[string]any{"type": "event", "ref": 8, "target": "c2:0", "event": "click"})
	if m, raw := recv2(t, c); m.Type != "patch" || m.Ref != 8 || !strings.Contains(raw, "a1") {
		t.Fatalf("event on the page navigated to, after it slept: %s", raw)
	}
}

func TestSleepingPageJoinsAgain(t *testing.T) {
	app, srv := sleepServer(t)
	c := joinNative(t, srv, "/two")
	waitSleeping(t, app, 1)
	send(t, c, map[string]any{"type": "join", "ref": 2, "v": 2})
	if m, raw := recv2(t, c); m.Type != "render" || m.Ref != 2 {
		t.Fatalf("rejoin of a page asleep: %s", raw)
	}
	if app.LiveSleeping() != 0 {
		t.Fatal("a rejoined page is counted asleep")
	}
}

// Pages that end asleep, closed by the browser or by the app, leave nothing
// in the table of stored trees.
func TestSleepingPagesDrainTheStore(t *testing.T) {
	before := live.TreeStoreStats()
	app, srv := sleepServer(t)
	var conns []*websocket.Conn
	for _, p := range []string{"/two", "/two", "/chat/go", "/counter"} {
		conns = append(conns, joinNative(t, srv, p))
	}
	waitSleeping(t, app, len(conns))
	if mid := live.TreeStoreStats(); mid.Refs <= before.Refs {
		t.Fatalf("sleeping pages hold nothing: %+v → %+v", before, mid)
	}
	// browsers that read, so that a close handshake completes as soon as it
	// is sent; two of them leave on their own, the app closes the others
	for _, c := range conns {
		go func() { c.Read(context.Background()) }()
	}
	conns[0].Close(websocket.StatusNormalClosure, "")
	conns[1].CloseNow()
	app.CloseLive(func(context.Context) bool { return true })
	deadline := time.Now().Add(20 * time.Second)
	for {
		after := live.TreeStoreStats()
		if app.LiveSleeping() == 0 && app.LiveSleepBytes() == 0 && app.LiveConns() == 0 && after.Refs <= before.Refs {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the pages ended: %d asleep, %d connections, table %+v, before %+v", app.LiveSleeping(), app.LiveConns(), after, before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A page that can't be written down stays as it is and works.
type holdsPointer struct {
	ui.Live
	n *int
}

func (h *holdsPointer) Inc() { *h.n++ }
func (h *holdsPointer) Render() ui.Node {
	return ui.El("button", []ui.Attr{{Name: "onClick", Value: ui.On(h.Inc)}}, ui.Text(*h.n))
}

func TestPageThatCannotSleepStaysAwake(t *testing.T) {
	nativeV2(t)
	app := New(Only("none"), LiveHibernateAfter(sleepAfter))
	n := 0
	app.Get("/p", func() ui.Node { return ui.Component("p#1", nil, &holdsPointer{n: &n}) })
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := joinNative(t, srv, "/p")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, refused, _ := app.LiveSleepStats(); refused > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the attempt to sleep was never made")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if app.LiveSleeping() != 0 {
		t.Fatal("a page holding a pointer was put to sleep")
	}
	send(t, c, map[string]any{"type": "event", "ref": 2, "target": "c1:0", "event": "click"})
	if m, raw := recv2(t, c); m.Type != "patch" || m.Ref != 2 || !strings.Contains(raw, "1") {
		t.Fatalf("event: %s", raw)
	}
}

func TestHibernateAfterIsOffByDefault(t *testing.T) {
	nativeV2(t)
	app := liveApp()
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	joinNative(t, srv, "/two")
	time.Sleep(100 * time.Millisecond)
	if app.LiveSleeping() != 0 {
		t.Fatal("a page slept without LiveHibernateAfter")
	}
}

// A page that sleeps past LiveIdleTimeout ends as a page awake does: its socket
// closes with the idle code and it holds nothing.
func TestSleepingPageEndsOnIdleTimeout(t *testing.T) {
	before := live.TreeStoreStats()
	app, srv := sleepServer(t, LiveIdleTimeout(400*time.Millisecond))
	c := joinNative(t, srv, "/two")
	waitSleeping(t, app, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if got := websocket.CloseStatus(err); got != closeIdle {
		t.Fatalf("closed with %d (%v), want %d", got, err, closeIdle)
	}
	deadline := time.Now().Add(5 * time.Second)
	for app.LiveSleeping() != 0 || app.LiveSleepBytes() != 0 || live.TreeStoreStats().Refs > before.Refs {
		if time.Now().After(deadline) {
			t.Fatalf("%d pages asleep, %d bytes, table %+v, before %+v", app.LiveSleeping(), app.LiveSleepBytes(), live.TreeStoreStats(), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A page on the event stream (the transport of LiveEvents, and the socket's
// fallback) sleeps and wakes as a socket's does.
func TestSleepingPageOnTheEventStream(t *testing.T) {
	app, srv := sleepServer(t)
	_, tok := pageToken(t, srv, "/chat/go")
	c, res := dialSSE(t, srv, tok, nil)
	if c == nil {
		t.Fatalf("stream: %d", res.StatusCode)
	}
	sendSSE(t, c, map[string]any{"type": "join", "ref": 1, "v": 2})
	if m := mustSSE(t, c); m.Type != live.Render || m.V != 2 {
		t.Fatalf("join: %+v", m)
	}
	waitSleeping(t, app, 1)
	if err := app.Broadcast(context.Background(), "room:go", said{"one"}); err != nil {
		t.Fatal(err)
	}
	if m := mustSSE(t, c); m.Type != live.PatchMsg || !strings.Contains(js(m), "one") {
		t.Fatalf("a broadcast to the page asleep: %+v", m)
	}
	waitSleeping(t, app, 1)
	sendSSE(t, c, map[string]any{"type": "event", "ref": 2, "target": "c1:0", "event": "submit", "form": map[string][]string{"text": {"two"}}})
	var saw string
	for range 2 {
		saw += js(mustSSE(t, c))
	}
	if !strings.Contains(saw, "one|two") {
		t.Fatalf("the page's log after the sleep: %s", saw)
	}
}

func js(m live.ServerMessage) string { b, _ := json.Marshal(m); return string(b) }

var breakAfterSleep atomic.Bool

// brittle renders until breakAfterSleep says otherwise.
type brittle struct {
	ui.Live
	n int
}

func (b *brittle) Render() ui.Node {
	if breakAfterSleep.Load() {
		ui.Must(0, errors.New("the render failed"))
	}
	return ui.El("b", nil, ui.Text(b.n))
}

// A page whose render fails as it wakes closes to load again, counted as a
// failed wake, and holds nothing.
func TestSleepingPageThatFailsToWakeEnds(t *testing.T) {
	before := live.TreeStoreStats()
	nativeV2(t)
	app := New(Only("none"), LiveHibernateAfter(sleepAfter))
	app.Get("/b", func() ui.Node { return ui.Component("b#1", nil, &brittle{n: 3}) })
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	c := joinNative(t, srv, "/b")
	waitSleeping(t, app, 1)
	breakAfterSleep.Store(true)
	defer breakAfterSleep.Store(false)
	send(t, c, map[string]any{"type": "event", "ref": 2, "target": "c1:0", "event": "click"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err := c.Read(ctx)
	if got := websocket.CloseStatus(err); got != closeReload {
		t.Fatalf("closed with %d (%v), want %d", got, err, closeReload)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, _, _, failed := app.LiveSleepStats()
		if failed == 1 && app.LiveSleeping() == 0 && app.LiveSleepBytes() == 0 && app.LiveConns() == 0 && live.TreeStoreStats().Refs <= before.Refs {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed %d, %d asleep, %d bytes, %d conns, table %+v, before %+v", failed, app.LiveSleeping(), app.LiveSleepBytes(), app.LiveConns(), live.TreeStoreStats(), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
