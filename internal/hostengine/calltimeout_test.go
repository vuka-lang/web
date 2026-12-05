package hostengine

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The call timeout and the stuck-process watchdog (#241, calltimeout.go).

// stuckPingFor shortens the watchdog's ping window for the test and
// restores it after.
func stuckPingFor(t *testing.T, d time.Duration) {
	t.Helper()
	was := stuckPing
	stuckPing = d
	t.Cleanup(func() { stuckPing = was })
}

// hangBehaviors is the test app with two of Counter's declared events
// repurposed: Save is slow but returns, SetTone never returns; each is
// counted.
func hangBehaviors(d time.Duration, sleeps, hangs *atomic.Int32) map[string]hosttest.Behavior {
	bs := hosttest.Behaviors()
	c := bs["Counter"]
	c.Events["Save"] = func(st map[string]any, _ []any) (map[string]any, error) {
		sleeps.Add(1)
		time.Sleep(d)
		return st, nil
	}
	c.Events["SetTone"] = func(map[string]any, []any) (map[string]any, error) {
		hangs.Add(1)
		select {} // never returns
	}
	bs["Counter"] = c
	return bs
}

// A slow handler that still returns within the call timeout is left
// alone: the call answers, and the connection stays.
func TestCallTimeoutSlowCallAnswers(t *testing.T) {
	var sleeps, hangs atomic.Int32
	h := newTestHostOf(t, hangBehaviors(250*time.Millisecond, &sleeps, &hangs))
	base, pc, _ := startEngine(t, h, Config{CallTimeout: "5s"}, json.RawMessage(hosttest.AppManifest))
	ws, html := join(t, base, "/")
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Save", "event": "click"})
	if m := must(t, ws); m.Error != "" {
		t.Fatalf("a slow call under the timeout failed: %q", m.Error)
	}
	select {
	case <-pc.Done():
		t.Fatal("the connection was closed under a slow call")
	default:
	}
}

// A call past the timeout fails with an error naming the handler; the
// process, still answering (ping rides the connection's reader), is not
// killed, and the engine never retries the call.
func TestCallTimeoutFailsTheCall(t *testing.T) {
	stuckPingFor(t, 150*time.Millisecond)
	var sleeps, hangs atomic.Int32
	h := newTestHostOf(t, hangBehaviors(0, &sleeps, &hangs))
	base, pc, _ := startEngine(t, h, Config{CallTimeout: "200ms"}, json.RawMessage(hosttest.AppManifest))
	ws, html := join(t, base, "/")
	defer ws.CloseNow()
	id := instanceID(t, html)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":SetTone", "event": "click"})
	m := must(t, ws)
	if !strings.Contains(m.Error, "the event SetTone of Counter passed the call timeout (200ms)") {
		t.Fatalf("the timeout's error: %q", m.Error)
	}
	// the process answers ping, so the watchdog leaves it be: later calls work
	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": id + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error != "" {
		t.Fatalf("a call after the timeout: %q", m.Error)
	}
	time.Sleep(3 * stuckPing) // past any probe
	select {
	case <-pc.Done():
		t.Fatal("an answering process was killed")
	default:
	}
	if n := hangs.Load(); n != 1 {
		t.Fatalf("the hung call ran %d times: a timed-out call is never retried", n)
	}
}

// An endpoint past the timeout answers 504, naming the endpoint.
func TestCallTimeoutEndpoint(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	h, _ := newEndpointHost(t, func(host.Request) (host.Response, error) {
		<-block
		return host.Response{Status: 204}, nil
	})
	base, _, _, _ := startEngineReady(t, h, Config{CallTimeout: "200ms"}, map[string]any{"manifest": endpointManifest(t), "caps": []string{"update", "endpoints"}})
	res, body := do(t, "POST", base+"/api/items", "", nil)
	if res.StatusCode != 504 || !strings.Contains(body, "the endpoint POST /api/items passed the call timeout (200ms)") {
		t.Fatalf("a hung endpoint: %d %s", res.StatusCode, body)
	}
}

// wedgeable wraps a connection's handler so a test can wedge its
// "reader": once wedged, every request — ping included — blocks until the
// connection closes, as a process stuck in native code neither runs its
// handlers nor reads frames.
type wedgeable struct {
	inner  hostproto.Handler
	wedged atomic.Bool
}

func (w *wedgeable) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if w.wedged.Load() {
		<-ctx.Done() // the connection closing is the only way out
		return nil, ctx.Err()
	}
	return w.inner(ctx, method, params)
}

// stuckHost is a host serving from several connections, any of which a
// test can wedge whole; Sleep sleeps a second, Bump counts its runs.
type stuckHost struct {
	sock  string
	bumps atomic.Int32

	mu     sync.Mutex
	conns  []*hostproto.Conn
	wedges []*wedgeable
	joined int
}

func newStuckHost(t *testing.T) *stuckHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &stuckHost{sock: filepath.Join(dir, "host.sock")}
	bs := hosttest.Behaviors()
	c := bs["Counter"]
	c.Events["Save"] = func(st map[string]any, _ []any) (map[string]any, error) {
		time.Sleep(time.Second)
		return st, nil
	}
	c.Events["SetTone"] = func(st map[string]any, _ []any) (map[string]any, error) {
		h.bumps.Add(1)
		return st, nil
	}
	bs["Counter"] = c
	fake := hosttest.NewFake(bs)
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	params := map[string]any{"manifest": json.RawMessage(hosttest.AppManifest), "caps": []string{"update"}}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			w := &wedgeable{inner: hostproto.Serve(fake)}
			h.mu.Lock()
			idx := len(h.conns)
			pc := hostproto.New(nc, w.handle)
			h.conns = append(h.conns, pc)
			h.wedges = append(h.wedges, w)
			h.mu.Unlock()
			t.Cleanup(func() { pc.Close() })
			if idx == 0 {
				continue // the test sends the first ready
			}
			go func() {
				var res readyResult
				if pc.Call(context.Background(), "ready", params, &res) == nil {
					h.mu.Lock()
					h.joined++
					h.mu.Unlock()
				}
			}()
		}
	}()
	return h
}

func (h *stuckHost) conn(i int) *hostproto.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i >= len(h.conns) {
		return nil
	}
	return h.conns[i]
}

func (h *stuckHost) wedge(i int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wedges[i].wedged.Store(true)
}

func (h *stuckHost) live() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.conns {
		select {
		case <-c.Done():
		default:
			n++
		}
	}
	return n
}

func (h *stuckHost) joinedN() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.joined
}

// startStuck runs the engine against h with cfg, readies it and, when n
// is above one, asks for n connections and waits for them.
func startStuck(t *testing.T, h *stuckHost, cfg Config, n int) (string, *hostproto.Conn) {
	t.Helper()
	cfg.HostSock, cfg.Addr = h.sock, "127.0.0.1:0"
	done, ended := make(chan error, 1), make(chan struct{})
	go func() { done <- Run(context.Background(), cfg); close(ended) }()
	waitFor(t, "the engine's first connection", func() bool { return h.conn(0) != nil })
	first := h.conn(0)
	var res readyResult
	if err := first.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(hosttest.AppManifest), "caps": []string{"update"}}, &res); err != nil {
		t.Fatalf("ready: %v", err)
	}
	if n > 1 {
		var pr processesResult
		if err := first.Call(context.Background(), "processes", map[string]any{"count": n}, &pr); err != nil {
			t.Fatalf("processes: %v", err)
		}
		waitFor(t, "the engine's connections", func() bool { return h.joinedN() == n-1 })
	}
	t.Cleanup(func() {
		first.Close()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			t.Error("the engine didn't end with its first connection")
		}
	})
	return "http://" + res.Addr, first
}

// A process that stops answering anything — the probing ping included —
// is stuck: the engine closes its connection, as a crash, dials a
// replacement, and the failed call is never retried.
func TestWatchdogReplacesStuckProcess(t *testing.T) {
	stuckPingFor(t, 300*time.Millisecond)
	h := newStuckHost(t)
	var logs syncBuf
	base, _ := startStuck(t, h, Config{CallTimeout: "300ms", Log: log.New(&logs, "", 0)}, 2)

	// wedge the second connection, then occupy the first with a slow call
	// of one page so another page's call is scheduled onto the wedged one
	h.wedge(1)
	wsA, htmlA := join(t, base, "/")
	defer wsA.CloseNow()
	wsB, htmlB := join(t, base, "/")
	defer wsB.CloseNow()
	send(t, wsA, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, htmlA) + ":Save", "event": "click"})
	time.Sleep(50 * time.Millisecond) // the Sleep call is in flight on the first connection
	idB := instanceID(t, htmlB)
	send(t, wsB, map[string]any{"type": "event", "ref": 2, "target": idB + ":SetTone", "event": "click"})
	m := must(t, wsB)
	if !strings.Contains(m.Error, "the event SetTone of Counter passed the call timeout (300ms)") {
		t.Fatalf("the wedged call's error: %q", m.Error)
	}
	// the wedged connection is closed and a replacement dialed
	waitFor(t, "the stuck connection to close", func() bool {
		c := h.conn(1)
		select {
		case <-c.Done():
			return true
		default:
			return false
		}
	})
	waitFor(t, "a replacement connection", func() bool { return h.live() == 2 && h.joinedN() >= 2 })
	if !strings.Contains(logs.String(), "a host process is stuck") {
		t.Fatalf("the log doesn't name the stuck process: %s", logs.String())
	}
	if n := h.bumps.Load(); n != 0 {
		t.Fatalf("the failed call ran %d times: a call lost to a stuck process is never retried", n)
	}
	// the app still serves on the replacement
	send(t, wsB, map[string]any{"type": "event", "ref": 3, "target": idB + ":Inc", "event": "click"})
	if m := must(t, wsB); m.Error != "" {
		t.Fatalf("after the replacement: %q", m.Error)
	}
}

// The first connection is the host's main process: stuck, it is reported
// and kept — closing it would be the host gone.
func TestWatchdogKeepsFirstConnection(t *testing.T) {
	stuckPingFor(t, 200*time.Millisecond)
	h := newStuckHost(t)
	var logs syncBuf
	base, first := startStuck(t, h, Config{CallTimeout: "200ms", Log: log.New(&logs, "", 0)}, 1)
	ws, html := join(t, base, "/")
	defer ws.CloseNow()
	h.wedge(0)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); !strings.Contains(m.Error, "passed the call timeout") {
		t.Fatalf("the wedged call's error: %q", m.Error)
	}
	waitFor(t, "the stuck report", func() bool { return strings.Contains(logs.String(), "the host's main process is stuck") })
	select {
	case <-first.Done():
		t.Fatal("the first connection was closed")
	default:
	}
}

// The flag and the default resolve as documented.
func TestCallTimeoutResolution(t *testing.T) {
	for _, c := range []struct {
		flag string
		want time.Duration
		err  bool
	}{
		{"", defaultCallTimeout, false},
		{"2s", 2 * time.Second, false},
		{"off", 0, false},
		{"OFF", 0, false},
		{"-5s", 0, true},
		{"nonsense", 0, true},
	} {
		d, err := callTimeout(Config{CallTimeout: c.flag}, false)
		if (err != nil) != c.err || d != c.want {
			t.Errorf("callTimeout(%q): %v, %v", c.flag, d, err)
		}
	}
}

// callLabel names every call kind a timeout's error can carry.
func TestCallLabels(t *testing.T) {
	for _, c := range []struct {
		params any
		want   string
	}{
		{host.MountRequest{Component: "Counter"}, "mounting Counter"},
		{host.EventRequest{Component: "Counter", Event: "Add"}, "the event Add of Counter"},
		{host.Request{Method: "GET", Endpoint: "/api/items"}, "the endpoint GET /api/items"},
		{hostproto.CronRequest{Name: "daily"}, "the cron daily"},
		{map[string]any{}, "the load_user call"},
	} {
		if got := callLabel("load_user", c.params); got != c.want {
			t.Errorf("callLabel(%T): %q, not %q", c.params, got, c.want)
		}
	}
}
