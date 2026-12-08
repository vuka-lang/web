package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// testHost is a host process as a goroutine: it listens on a real unix
// socket, runs the test app's components (hosttest's counter, feed and
// item page) behind host protocol v0, and records what the engine asked.
type testHost struct {
	*hosttest.Fake
	sock  string
	tcp   string // set instead of sock by newTCPTestHost (transport_test.go)
	token string // the TCP transport's per-run token
	conn  chan *hostproto.Conn

	// serve, when set, is what answers the engine in place of the Fake: a
	// bridge wrapping it with the calls a test needs (a method a part runs)
	serve atomic.Pointer[host.HostBridge]
}

// bridge is what the host's socket serves.
func (h *testHost) bridge() host.HostBridge {
	if b := h.serve.Load(); b != nil {
		return *b
	}
	return h.Fake
}

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	return newTestHostOf(t, hosttest.Behaviors())
}

// newTestHostOf is a test host running the behaviors bs.
func newTestHostOf(t *testing.T, bs map[string]hosttest.Behavior) *testHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke") // short: a socket path has a length limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{Fake: hosttest.NewFake(bs), sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(h.bridge()))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h
}

// engine runs the engine against h, sends ready (with the manifest when
// the file isn't given) and returns the engine's address and the host's
// end of the socket; the run's error arrives on the channel.
func startEngine(t *testing.T, h *testHost, cfg Config, readyManifest json.RawMessage) (string, *hostproto.Conn, chan error) {
	t.Helper()
	params := map[string]any{}
	if readyManifest != nil {
		params["manifest"] = readyManifest
	}
	base, pc, done, _ := startEngineReady(t, h, cfg, params)
	return base, pc, done
}

// startEngineReady is startEngine sending ready with params, returning
// ready's result too.
func startEngineReady(t *testing.T, h *testHost, cfg Config, params map[string]any) (string, *hostproto.Conn, chan error, readyResult) {
	t.Helper()
	if h.tcp != "" {
		cfg.HostTCP = h.tcp
		if cfg.HostToken == "" {
			cfg.HostToken = h.token
		}
	} else {
		cfg.HostSock = h.sock
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.Log == nil {
		cfg.Log = log.New(io.Discard, "", 0)
	}
	done, ended := make(chan error, 1), make(chan struct{})
	go func() { done <- Run(context.Background(), cfg); close(ended) }()
	var pc *hostproto.Conn
	select {
	case pc = <-h.conn:
	case err := <-done:
		t.Fatalf("the engine ended: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the engine never connected")
	}
	var res readyResult
	if err := pc.Call(context.Background(), "ready", params, &res); err != nil {
		t.Fatalf("ready: %v", err)
	}
	if res.Addr == "" {
		t.Fatal("ready: no addr")
	}
	t.Cleanup(func() {
		pc.Close()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			t.Error("the engine didn't end with its socket")
		}
	})
	return "http://" + res.Addr, pc, done, res
}

func manifestFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(hosttest.AppManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

var tokenRe = regexp.MustCompile(`data-vk-token="([^"]+)"`)

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// join loads the page at path and joins its live socket (protocol v1:
// HTML renders and per-component HTML patches).
func join(t *testing.T, base, path string) (*websocket.Conn, string) {
	t.Helper()
	code, html := get(t, base+path)
	m := tokenRe.FindStringSubmatch(html)
	if code != 200 || m == nil {
		t.Fatalf("%s: %d, not a live page: %s", path, code, html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	send(t, ws, map[string]any{"type": "join", "ref": 1})
	r := must(t, ws)
	if r.Type != live.Render || r.Ref != 1 {
		t.Fatalf("join: %+v", r)
	}
	return ws, r.HTML
}

func send(t *testing.T, c *websocket.Conn, m map[string]any) {
	t.Helper()
	b, _ := json.Marshal(m)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func recv(c *websocket.Conn, wait time.Duration) (live.ServerMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var m live.ServerMessage
	_, b, err := c.Read(ctx)
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	return m, err
}

func must(t *testing.T, c *websocket.Conn) live.ServerMessage {
	t.Helper()
	m, err := recv(c, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func instanceID(t *testing.T, html string) string {
	t.Helper()
	m := regexp.MustCompile(`data-vk-id="(c\d+)"`).FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no instance in %s", html)
	}
	return m[1]
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The engine end to end over a real unix socket: the host's ready, the
// counter's first render over HTTP, a live client joining and clicking,
// the host given the event with the state and the arguments, the patch
// reaching the client, a publish re-rendering the subscribed pages, and
// unmount sent when a page goes away.
func TestEngineEndToEnd(t *testing.T) {
	h := newTestHost(t)
	base, hc, _ := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)

	// HTTP: the counter's first render, a whole live page
	code, page := get(t, base+"/?ref=x")
	if code != 200 || !strings.Contains(page, "<!DOCTYPE html>") || !strings.Contains(page, `<p class="count">0</p>`) ||
		!strings.Contains(page, `<title>app</title>`) || !tokenRe.MatchString(page) {
		t.Fatalf("GET /: %d %s", code, page)
	}
	mounts := h.CallsOf("mount")
	if len(mounts) != 1 || mounts[0].Component != "Counter" || mounts[0].URL != "/?ref=x" || js(mounts[0].State) != `{}` {
		t.Fatalf("mount: %+v", mounts)
	}
	if code, _ := get(t, base+"/nowhere"); code != 404 {
		t.Fatalf("an unrouted path: %d", code)
	}

	// a live client joins (adopting the render's session: no second mount)
	h.Reset()
	ws, html := join(t, base, "/")
	if !strings.Contains(html, `<p class="count">0</p>`) {
		t.Fatalf("join: %s", html)
	}
	id := instanceID(t, html)
	mounts = h.CallsOf("mount")
	if len(mounts) != 1 {
		t.Fatalf("join mounted %d times", len(mounts))
	}
	session := mounts[0].Session

	// a click: the send's Push step, as the runtime sends it
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Add", "event": "click", "args": []any{2}})
	m := must(t, ws)
	if m.Type != live.PatchMsg || m.Ref != 2 || m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="count">2</p>`) {
		t.Fatalf("Add: %+v", m)
	}
	evs := h.CallsOf("event")
	if len(evs) != 1 || evs[0].Event != "Add" || evs[0].Session != session || js(evs[0].Args) != `[2]` || js(evs[0].State) != `{"count":0}` {
		t.Fatalf("event: %+v", evs)
	}

	// a send without arguments, then a form's submit
	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": id + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="count">3</p>`) {
		t.Fatalf("Inc: %+v", m)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 4, "target": id + ":Save", "event": "submit", "form": map[string][]string{"label": {"hi <you>"}}})
	if m := must(t, ws); m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="label">hi &lt;you&gt;</p>`) {
		t.Fatalf("Save: %+v", m)
	}
	if evs := h.CallsOf("event"); !reflect.DeepEqual(evs[2].Args, []any{map[string]any{"label": "hi <you>"}}) || js(evs[2].State) != `{"count":3}` {
		t.Fatalf("Save: %+v", evs[2])
	}

	// a handler raising: the host's err frame is the event's error, the
	// state kept
	send(t, ws, map[string]any{"type": "event", "ref": 5, "target": id + ":Fail", "event": "click"})
	if m := must(t, ws); m.Ref != 5 || m.Error != "the handler raised" || len(m.Updates) != 0 {
		t.Fatalf("Fail: %+v", m)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 6, "target": id + ":Inc", "event": "click"})
	if m := must(t, ws); !strings.Contains(m.Updates[0].HTML, `<p class="count">4</p>`) {
		t.Fatalf("after Fail: %+v", m)
	}

	// publish: the host broadcasts on a topic, each subscribed page's
	// instance gets info and re-renders; a page subscribed elsewhere
	// doesn't
	feedA, feedHTML := join(t, base, "/feed/lobby")
	feedB, _ := join(t, base, "/feed/lobby")
	if !strings.Contains(feedHTML, `<h2>lobby</h2>`) {
		t.Fatalf("feed: %s", feedHTML)
	}
	h.Reset()
	if err := hc.Call(context.Background(), "publish", map[string]any{"topic": "feed", "data": map[string]any{"op": "add", "id": 1, "text": "hello", "tags": []string{"a", "b"}}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*websocket.Conn{feedA, feedB} {
		m := must(t, c)
		if m.Type != live.PatchMsg || m.Ref != 0 || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<span>hello</span><i>a</i><i>b</i>`) {
			t.Fatalf("feed broadcast: %+v", m)
		}
	}
	// the two pages hold one state under one key (the room): one info
	// call for both, its result each page's (vuka-lang/web#159)
	if infos := h.CallsOf("info"); len(infos) != 1 ||
		infos[0].Topic != "feed" || infos[0].Component != "Feed" || js(infos[0].State) != `{"items":[],"room":"lobby"}` {
		t.Fatalf("info: %+v", infos)
	}
	if err := hc.Call(context.Background(), "publish", map[string]any{"topic": "counts", "data": 10}, nil); err != nil {
		t.Fatal(err)
	}
	if m := must(t, ws); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="count">14</p>`) {
		t.Fatalf("counts broadcast: %+v", m)
	}
	// a page not subscribed to a topic hears nothing of it (a read given
	// up closes the socket: this page's last)
	other, _ := join(t, base, "/items/1")
	if err := hc.Call(context.Background(), "publish", map[string]any{"topic": "feed", "data": map[string]any{"op": "add", "id": 2, "text": "again"}}, nil); err != nil {
		t.Fatal(err)
	}
	if m := must(t, feedA); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<span>again</span>`) {
		t.Fatalf("second feed broadcast: %+v", m)
	}
	if m, err := recv(other, 200*time.Millisecond); err == nil {
		t.Fatalf("a page not subscribed to feed got %+v", m)
	}

	// a page closing unmounts its instance, fire-and-forget
	ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, "the counter's unmount", func() bool {
		for _, um := range h.CallsOf("unmount") {
			if um.Session == session && um.Component == "Counter" {
				return true
			}
		}
		return false
	})
}

// Protocol v2 (render trees): an event's reply is the changed dynamics,
// never the statics again.
func TestEngineTreePatch(t *testing.T) {
	h := newTestHost(t)
	base, _, _ := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	_, page := get(t, base+"/")
	tok := tokenRe.FindStringSubmatch(page)[1]
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+tok, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "join", "ref": 1, "v": 2})
	if m := must(t, ws); m.Type != live.Render || m.V != 2 || len(m.Trees) == 0 {
		t.Fatalf("v2 join: %+v", m)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": "c1:Inc", "event": "click"})
	m := must(t, ws)
	if m.Error != "" || len(m.Trees) != 1 || m.Trees[0].Full {
		t.Fatalf("v2 patch: %+v", m)
	}
	patch := js(m)
	if !strings.Contains(patch, `"1"`) || strings.Contains(patch, "<button") || strings.Contains(patch, "counter") {
		t.Fatalf("v2 patch sends statics: %s", patch)
	}
}

// URL binding: a bad path parameter is a 404, a bad query parameter a
// 422, the host never called.
func TestEngineURLErrors(t *testing.T) {
	h := newTestHost(t)
	base, _, _ := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	if code, body := get(t, base+"/items/7?category=toys&flag=true&price=2.5"); code != 200 || !strings.Contains(body, `data-id="7"`) || !strings.Contains(body, "toys true 2.5") {
		t.Fatalf("item: %d %s", code, body)
	}
	if code, _ := get(t, base+"/items/x"); code != 404 {
		t.Fatalf("a bad path parameter: %d", code)
	}
	if code, _ := get(t, base+"/items/7?price=cheap"); code != 422 {
		t.Fatalf("a bad query parameter: %d", code)
	}
	if n := len(h.CallsOf("mount")); n != 1 {
		t.Fatalf("mounts: %d", n)
	}
}

// The manifest: from ready alone when there is no file; the file's, with
// ready carrying the same one, else ready fails and the engine exits.
func TestEngineManifestSources(t *testing.T) {
	t.Run("ready alone", func(t *testing.T) {
		h := newTestHost(t)
		base, _, _ := startEngine(t, h, Config{}, json.RawMessage(hosttest.AppManifest))
		if code, body := get(t, base+"/"); code != 200 || !strings.Contains(body, `<p class="count">0</p>`) {
			t.Fatalf("%d %s", code, body)
		}
	})
	t.Run("file and the same in ready", func(t *testing.T) {
		h := newTestHost(t)
		base, _, _ := startEngine(t, h, Config{Manifest: manifestFile(t)}, json.RawMessage(hosttest.AppManifest))
		if code, _ := get(t, base+"/feed/x"); code != 200 {
			t.Fatal(code)
		}
	})
	for name, tc := range map[string]struct {
		file  bool
		ready string
		want  string
	}{
		"another in ready": {true, `{"v":0,"name":"other","routes":[],"components":[]}`, "isn't the manifest file's"},
		"none":             {false, "", "no manifest"},
		"invalid":          {false, `{"v":1,"name":"x","routes":[],"components":[]}`, "the manifest"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHost(t)
			cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
			if tc.file {
				cfg.Manifest = manifestFile(t)
			}
			done := make(chan error, 1)
			go func() { done <- Run(context.Background(), cfg) }()
			pc := <-h.conn
			params := map[string]any{}
			if tc.ready != "" {
				params["manifest"] = json.RawMessage(tc.ready)
			}
			err := pc.Call(context.Background(), "ready", params, nil)
			var he *host.Error
			if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, tc.want) {
				t.Fatalf("ready: %#v", err)
			}
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("run: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the engine didn't exit")
			}
		})
	}
}

// The host's requests out of turn: publish and stop before ready, ready
// twice, a method the engine doesn't have.
func TestEngineHostRequests(t *testing.T) {
	h := newTestHost(t)
	cfg := Config{HostSock: h.sock, Manifest: manifestFile(t), Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	t.Cleanup(func() { pc.Close(); <-done })
	code := func(err error) string {
		var he *host.Error
		if errors.As(err, &he) {
			return he.Code
		}
		return "no err frame: " + js(err)
	}
	ctx := context.Background()
	if c := code(pc.Call(ctx, "publish", map[string]any{"topic": "t"}, nil)); c != "not_ready" {
		t.Fatalf("publish before ready: %s", c)
	}
	if c := code(pc.Call(ctx, "stop", nil, nil)); c != "not_ready" {
		t.Fatalf("stop before ready: %s", c)
	}
	if c := code(pc.Call(ctx, "mount", nil, nil)); c != "unknown_method" {
		t.Fatalf("an engine method: %s", c)
	}
	if err := pc.Call(ctx, "ready", map[string]any{}, nil); err != nil {
		t.Fatal(err)
	}
	if c := code(pc.Call(ctx, "ready", map[string]any{}, nil)); c != "already_ready" {
		t.Fatalf("ready twice: %s", c)
	}
	if c := code(pc.Call(ctx, "publish", map[string]any{"data": 1}, nil)); c != "bad_params" {
		t.Fatalf("publish without a topic: %s", c)
	}
	if err := pc.Call(ctx, "publish", map[string]any{"topic": "nobody", "data": nil}, nil); err != nil {
		t.Fatalf("publish to no one: %v", err)
	}
}

// stop: the engine closes its live pages (unmounting them), answers stop,
// and Run returns nil.
func TestEngineStop(t *testing.T) {
	h := newTestHost(t)
	base, hc, done := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	ws, _ := join(t, base, "/")
	h.Reset()
	closed := make(chan error, 1)
	go func() { // a browser answers the close handshake at once
		_, err := recv(ws, 15*time.Second)
		closed <- err
	}()
	if err := hc.Call(context.Background(), "stop", nil, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
	// the live page was told the server went away
	if err := <-closed; websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("the page's socket: %v", err)
	}
	if _, err := http.Get(base + "/"); err == nil {
		t.Fatal("still serving")
	}
	if len(h.CallsOf("unmount")) != 1 {
		t.Fatalf("unmounts: %+v", h.Calls())
	}
}

// The host closing its socket ends the engine, gracefully.
func TestEngineHostGone(t *testing.T) {
	h := newTestHost(t)
	_, hc, done := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	hc.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Development logs the host's err frames with its message.
func TestEngineDevLogsErrFrames(t *testing.T) {
	h := newTestHost(t)
	var out syncBuf
	cfg := Config{HostSock: h.sock, Manifest: manifestFile(t), Addr: "127.0.0.1:0", Dev: true, Log: log.New(&out, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	t.Cleanup(func() { pc.Close(); <-done })
	var res struct{ Addr string }
	if err := pc.Call(context.Background(), "ready", nil, &res); err != nil {
		t.Fatal(err)
	}
	base := "http://" + res.Addr
	ws, html := join(t, base, "/")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Fail", "event": "click"})
	if m := must(t, ws); m.Error != "the handler raised" {
		t.Fatalf("Fail: %+v", m)
	}
	if !strings.Contains(out.String(), "event Fail of Counter: the host answered handler_failed: the handler raised") {
		t.Fatalf("log: %s", out.String())
	}
}

// A publish to M pages of a keyed component holding one state is one
// info call, whatever the host's caps: the engine applies its result to
// every page and each page's patch reaches its socket. A page holding
// another state is another call, given its own state (vuka-lang/web#159).
func TestEngineOneInfoPerGroup(t *testing.T) {
	for _, caps := range [][]string{{"update", "resubscribe"}, nil} {
		name := "caps"
		if caps == nil {
			name = "v0"
		}
		t.Run(name, func(t *testing.T) {
			h := newTestHostOf(t, feedBehaviors())
			params := map[string]any{}
			if caps != nil {
				params["caps"] = caps
			}
			base, hc, _, _ := startEngineReady(t, h, Config{Manifest: manifestFile(t)}, params)
			const m = 6
			var pages []*websocket.Conn
			var first string
			for range m {
				ws, html := join(t, base, "/")
				pages = append(pages, ws)
				if first == "" {
					first = html
				}
			}
			for round, n := range []int{3, 4} {
				h.Reset()
				publish(t, hc, "counts", n)
				want := []string{`<p class="count">3</p>`, `<p class="count">7</p>`}[round]
				for i, ws := range pages {
					if msg := must(t, ws); msg.Type != live.PatchMsg || msg.Error != "" || len(msg.Updates) != 1 || !strings.Contains(msg.Updates[0].HTML, want) {
						t.Fatalf("round %d: page %d got %+v", round, i, msg)
					}
				}
				if infos := h.CallsOf("info"); len(infos) != 1 || infos[0].Topic != "counts" || js(infos[0].Data) != js(n) {
					t.Fatalf("round %d: %d info calls for %d pages: %+v", round, len(infos), m, infos)
				}
			}

			// one page's own event: its state is another, and so is its call
			id := instanceID(t, first)
			send(t, pages[0], map[string]any{"type": "event", "ref": 2, "target": id + ":Inc", "event": "click"})
			if msg := must(t, pages[0]); msg.Error != "" {
				t.Fatalf("Inc: %+v", msg)
			}
			h.Reset()
			publish(t, hc, "counts", 1)
			for i, ws := range pages {
				want := `<p class="count">8</p>`
				if i == 0 {
					want = `<p class="count">9</p>`
				}
				if msg := must(t, ws); len(msg.Updates) != 1 || !strings.Contains(msg.Updates[0].HTML, want) {
					t.Fatalf("after Inc: page %d got %+v", i, msg)
				}
			}
			infos := h.CallsOf("info")
			if len(infos) != 2 {
				t.Fatalf("after Inc: %d info calls: %+v", len(infos), infos)
			}
			got := []string{js(infos[0].State), js(infos[1].State)}
			slices.Sort(got)
			if !reflect.DeepEqual(got, []string{`{"count":7}`, `{"count":8}`}) {
				t.Fatalf("after Inc: states %v", got)
			}
		})
	}
}

// A page put to sleep (HibernateAfter) costs the host nothing: it is not asked
// to mount the component again when the page wakes, the event after the sleep
// is answered as one before it, and the host is told the instance is gone when
// the page ends asleep.
func TestEngineHibernation(t *testing.T) {
	h := newTestHost(t)
	base, _, _ := startEngine(t, h, Config{Manifest: manifestFile(t), HibernateAfter: 30 * time.Millisecond}, nil)
	_, page := get(t, base+"/")
	tok := tokenRe.FindStringSubmatch(page)[1]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+tok, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "join", "ref": 1, "v": 2})
	if m := must(t, ws); m.Type != live.Render || m.V != 2 {
		t.Fatalf("v2 join: %+v", m)
	}
	for i := 1; i <= 3; i++ {
		time.Sleep(150 * time.Millisecond) // asleep, whatever its hibernation's pace
		send(t, ws, map[string]any{"type": "event", "ref": 1 + i, "target": "c1:Inc", "event": "click"})
		m := must(t, ws)
		if m.Error != "" || len(m.Trees) != 1 || m.Trees[0].Full || !strings.Contains(js(m), fmt.Sprintf(`"%d"`, i)) {
			t.Fatalf("event %d after a sleep: %s", i, js(m))
		}
	}
	if n := len(h.CallsOf("mount")); n != 1 {
		t.Fatalf("the host was asked to mount %d times: waking mounted again", n)
	}
	if n := len(h.CallsOf("event")); n != 3 {
		t.Fatalf("%d events reached the host, want 3", n)
	}
	session := h.CallsOf("mount")[0].Session
	time.Sleep(150 * time.Millisecond)
	if n := len(h.CallsOf("unmount")); n != 0 {
		t.Fatalf("%d unmounts while the page sleeps", n)
	}
	ws.Close(websocket.StatusNormalClosure, "")
	waitFor(t, "the unmount of a page that ended asleep", func() bool {
		for _, um := range h.CallsOf("unmount") {
			if um.Session == session {
				return true
			}
		}
		return false
	})
}
