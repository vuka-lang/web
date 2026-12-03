package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// procHost is a host serving from several "processes": each connection
// the engine dials is served by the same components, a connection after
// the first beginning with its own ready, as a host process does. Calls
// are recorded with the connection that took them.
type procHost struct {
	fake   *hosttest.Fake
	sock   string
	params map[string]any // ready's

	mu       sync.Mutex
	conns    []*hostproto.Conn
	joined   int
	byConn   map[int]int    // events per connection
	running  map[string]int // a session's events running now
	overlap  bool           // a session's events ran at once
	order    map[string][]float64
	unmounts []string
}

type procBridge struct {
	*hosttest.Fake
	h   *procHost
	idx int
}

func (b procBridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	h := b.h
	h.mu.Lock()
	h.byConn[b.idx]++
	h.running[req.Session]++
	if h.running[req.Session] > 1 {
		h.overlap = true
	}
	if len(req.Args) == 1 {
		if n, ok := req.Args[0].(float64); ok {
			h.order[req.Session] = append(h.order[req.Session], n)
		}
	}
	h.mu.Unlock()
	time.Sleep(2 * time.Millisecond) // a handler's work: calls overlap across sessions
	defer func() {
		h.mu.Lock()
		h.running[req.Session]--
		h.mu.Unlock()
	}()
	return b.Fake.Event(ctx, req)
}

func (b procBridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	return b.Fake.Update(ctx, req)
}

func (b procBridge) Unmount(ctx context.Context, req host.UnmountRequest) error {
	b.h.mu.Lock()
	b.h.unmounts = append(b.h.unmounts, req.Session)
	b.h.mu.Unlock()
	return b.Fake.Unmount(ctx, req)
}

func newProcHost(t *testing.T) *procHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &procHost{fake: hosttest.NewFake(hosttest.Behaviors()), sock: filepath.Join(dir, "host.sock"),
		params: map[string]any{"manifest": json.RawMessage(hosttest.AppManifest), "caps": []string{"update"}},
		byConn: map[int]int{}, running: map[string]int{}, order: map[string][]float64{}}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			params := h.readyParams()
			h.mu.Lock()
			idx := len(h.conns)
			pc := hostproto.New(c, hostproto.Serve(procBridge{h.fake, h, idx}))
			h.conns = append(h.conns, pc)
			h.mu.Unlock()
			t.Cleanup(func() { pc.Close() })
			if idx == 0 {
				continue // the test sends the first ready
			}
			go func() {
				var res readyResult
				if err := pc.Call(context.Background(), "ready", params, &res); err != nil {
					return
				}
				h.mu.Lock()
				h.joined++
				h.mu.Unlock()
			}()
		}
	}()
	return h
}

func (h *procHost) readyParams() map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.params
}

func (h *procHost) conn(i int) *hostproto.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i >= len(h.conns) {
		return nil
	}
	return h.conns[i]
}

func (h *procHost) live() int {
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

// startProcs runs the engine against h, readies it on the first
// connection and asks for n processes; it returns once the engine holds
// n connections.
func startProcs(t *testing.T, h *procHost, n int, logs io.Writer) (string, chan error) {
	t.Helper()
	if logs == nil {
		logs = io.Discard
	}
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(logs, "", 0)}
	done, ended := make(chan error, 1), make(chan struct{})
	go func() { done <- Run(context.Background(), cfg); close(ended) }()
	waitFor(t, "the engine's first connection", func() bool { return h.conn(0) != nil })
	first := h.conn(0)
	var res readyResult
	if err := first.Call(context.Background(), "ready", h.readyParams(), &res); err != nil {
		t.Fatalf("ready: %v", err)
	}
	var pr processesResult
	if err := first.Call(context.Background(), "processes", map[string]any{"count": n, "concurrency": 4}, &pr); err != nil || pr.Count != n {
		t.Fatalf("processes: %+v %v", pr, err)
	}
	waitFor(t, "the engine's connections", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.joined == n-1
	})
	t.Cleanup(func() {
		first.Close()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			t.Error("the engine didn't end with its first connection")
		}
	})
	return "http://" + res.Addr, done
}

// The engine schedules a host's calls over every connection the host
// asked for: pages' events spread over the processes, each session's
// calls one at a time and in order whichever process takes them, and a
// broadcast reaches every subscribed page.
func TestEngineProcessesSchedule(t *testing.T) {
	h := newProcHost(t)
	base, _ := startProcs(t, h, 3, nil)

	const pages, clicks = 6, 15
	type page struct {
		ws *websocket.Conn
		id string
	}
	ps := make([]page, pages)
	for i := range ps {
		ws, html := join(t, base, "/")
		ps[i] = page{ws, instanceID(t, html)}
	}
	var wg sync.WaitGroup
	errs := make(chan error, pages)
	for _, p := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// every click sent at once: the engine queues them
			for k := 1; k <= clicks; k++ {
				b, _ := json.Marshal(map[string]any{"type": "event", "ref": k + 1, "target": p.id + ":Add", "event": "click", "args": []any{k}})
				if err := p.ws.Write(context.Background(), websocket.MessageText, b); err != nil {
					errs <- err
					return
				}
			}
			for k := 1; k <= clicks; k++ {
				m, err := recv(p.ws, 10*time.Second)
				if err != nil {
					errs <- err
					return
				}
				if m.Error != "" {
					errs <- errors.New(m.Error)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	h.mu.Lock()
	served, overlap := 0, h.overlap
	for _, n := range h.byConn {
		if n > 0 {
			served++
		}
	}
	order := h.order
	h.mu.Unlock()
	if served < 2 {
		t.Fatalf("the events went to %d connection(s): %v", served, h.byConn)
	}
	if overlap {
		t.Fatal("a session's events ran at once")
	}
	if len(order) != pages {
		t.Fatalf("%d sessions sent events", len(order))
	}
	for s, seq := range order {
		for i, n := range seq {
			if int(n) != i+1 {
				t.Fatalf("session %s: events in the order %v", s, seq)
			}
		}
	}

	// a broadcast, published over a later connection, reaches every page
	feeds := make([]*websocket.Conn, 4)
	for i := range feeds {
		feeds[i], _ = join(t, base, "/feed/lobby")
	}
	if err := h.conn(2).Call(context.Background(), "publish", map[string]any{"topic": "feed", "data": map[string]any{"op": "add", "id": 1, "text": "hello"}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range feeds {
		if m := must(t, c); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<span>hello</span>`) {
			t.Fatalf("feed broadcast: %+v", m)
		}
	}
}

// A later connection closing is a host process gone: the engine dials
// again, the replacement joins, and the app keeps serving throughout.
func TestEngineProcessesReconnect(t *testing.T) {
	h := newProcHost(t)
	var logs syncBuf
	base, _ := startProcs(t, h, 3, &logs)
	ws, html := join(t, base, "/")
	id := instanceID(t, html)

	h.conn(1).Close() // a process dies
	waitFor(t, "a replacement connection", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.joined == 3
	})
	if n := h.live(); n != 3 {
		t.Fatalf("%d connections live", n)
	}
	if !strings.Contains(logs.String(), "connecting again") {
		t.Fatalf("logs: %s", logs.String())
	}
	for k := 1; k <= 6; k++ {
		send(t, ws, map[string]any{"type": "event", "ref": k + 1, "target": id + ":Add", "event": "click", "args": []any{1}})
		if m := must(t, ws); m.Error != "" || !strings.Contains(m.Updates[0].HTML, fmt.Sprintf(`<p class="count">%d</p>`, k)) {
			t.Fatalf("click %d: %+v", k, m)
		}
	}
}

// stop over a later connection stops the engine, as over the first.
func TestEngineProcessesStop(t *testing.T) {
	h := newProcHost(t)
	_, done := startProcs(t, h, 2, nil)
	if err := h.conn(1).Call(context.Background(), "stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the engine didn't stop")
	}
}

// A later connection serving another app is refused; processes before
// ready, or with a bad count, is an error.
func TestEngineProcessesRefusals(t *testing.T) {
	h := newProcHost(t)
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	go Run(context.Background(), cfg)
	waitFor(t, "the first connection", func() bool { return h.conn(0) != nil })
	first := h.conn(0)
	defer first.Close()
	var he *host.Error
	if err := first.Call(context.Background(), "processes", map[string]any{"count": 2}, nil); !errors.As(err, &he) || he.Code != "not_ready" {
		t.Fatalf("processes before ready: %v", err)
	}
	if err := first.Call(context.Background(), "ready", h.readyParams(), nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []map[string]any{{}, {"count": 0}, {"count": 5000}, {"count": 2, "concurrency": -1}} {
		if err := first.Call(context.Background(), "processes", bad, nil); !errors.As(err, &he) || he.Code != "bad_params" {
			t.Fatalf("processes %v: %v", bad, err)
		}
	}
	h.mu.Lock()
	h.params = map[string]any{"manifest": json.RawMessage(`{"name":"other","components":[],"routes":[]}`), "caps": []string{"update"}}
	h.mu.Unlock()
	if err := first.Call(context.Background(), "processes", map[string]any{"count": 2}, nil); err != nil {
		t.Fatal(err)
	}
	// the second connection's ready fails: it never joins
	waitFor(t, "a second connection", func() bool { return h.conn(1) != nil })
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	joined := h.joined
	h.mu.Unlock()
	if joined != 0 {
		t.Fatal("a process serving another app joined")
	}
}

// Every process of a host shares the one cache: a value one connection
// sets, another reads, and a delete over a third is seen by all.
func TestEngineProcessesShareCache(t *testing.T) {
	h := newProcHost(t)
	h.mu.Lock()
	h.params = map[string]any{"manifest": json.RawMessage(hosttest.AppManifest), "caps": []string{"update", "cache"}}
	h.mu.Unlock()
	startProcs(t, h, 3, nil)
	kvSet(t, h.conn(0), "greeting", "hello", 0)
	for i := 1; i < 3; i++ {
		if got := kvGet(t, h.conn(i), "greeting"); got != `"hello"` {
			t.Fatalf("process %d reads %q", i, got)
		}
	}
	if err := h.conn(2).Call(context.Background(), "cache_delete", map[string]any{"key": "greeting"}, nil); err != nil {
		t.Fatalf("cache_delete: %v", err)
	}
	if got := kvGet(t, h.conn(1), "greeting"); got != "" {
		t.Fatalf("after the delete process 1 reads %q", got)
	}
}
