package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
)

// Replicas (#186) with the real command: two engine processes, each with
// its host, configured as a host SDK configures them — [server] relay,
// live_key and replicas declared in the manifest, set by the environment
// — on one Redis (the fake, in this process). A publish on one patches a
// page of the other; presence lists hold both engines' members; a cache
// purge on one drops the other's entry; each cron tick runs once; replicas
// without a relay fail ready.

const replicasManifest = `{"v":0,"name":"rep",
 "config":[{"section":"server","fields":{"addr":"string","relay":"string","live_key":"string","replicas":"int"},"from":"the test"}],
 "routes":[
  {"path":"/","component":"Counter"},
  {"path":"/room","component":"Room"},
  {"path":"/cached","component":"Plain","cache":{"ttl":60,"tags":["items"]}}],
 "components":[
  {"name":"Counter","events":[],"state":{"count":{"kind":"int"}},
   "ir":{"s":["<p class=\"count\">","</p>"],"d":[{"t":"v","p":["count"],"esc":"text"}]}},
  {"name":"Room","events":[],"state":{"who":{"kind":"string","url":"who"},"online":{"kind":"presence","topic":{"const":"lobby"}}},
   "ir":{"s":["<ul class=\"online\">","</ul>"],"d":[{"t":"for","over":["online"],"as":"m","key":["key"],"tree":{"s":["<li>","</li>"],"d":[{"t":"v","p":["m","key"],"esc":"text"}]}}]}},
  {"name":"Plain","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<p class=\"m\">","</p>"],"d":[{"t":"v","p":["m"],"esc":"text"}]}}],
 "crons":[{"name":"beat","spec":"@every 1s"}]}`

// replicaHost answers the manifest's calls: Counter adds what it hears
// on "counts"; Room tracks its visitor on "lobby"; Plain shows its
// mount's number; cron ticks are recorded.
type replicaHost struct {
	mu     sync.Mutex
	mounts int
	ticks  []string
}

func (h *replicaHost) Mount(_ context.Context, req host.MountRequest) (host.MountResult, error) {
	h.mu.Lock()
	h.mounts++
	n := h.mounts
	h.mu.Unlock()
	st := maps.Clone(req.State)
	if st == nil {
		st = map[string]any{}
	}
	switch req.Component {
	case "Counter":
		st["count"] = 0
		return host.MountResult{State: st, Subscribe: []string{"counts"}}, nil
	case "Room":
		return host.MountResult{State: st, Track: []host.Track{{Topic: "lobby", Key: fmt.Sprint(st["who"])}}}, nil
	}
	st["m"] = n
	return host.MountResult{State: st}, nil
}

func (h *replicaHost) Event(_ context.Context, req host.EventRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (h *replicaHost) Info(_ context.Context, req host.InfoRequest) (host.StateResult, error) {
	st := maps.Clone(req.State)
	if req.Component == "Counter" {
		c, _ := st["count"].(float64)
		n, _ := req.Data.(float64)
		st["count"] = c + n
	}
	return host.StateResult{State: st}, nil
}

func (h *replicaHost) Unmount(context.Context, host.UnmountRequest) error { return nil }

func (h *replicaHost) Cron(_ context.Context, req hostproto.CronRequest) error {
	h.mu.Lock()
	h.ticks = append(h.ticks, req.Tick)
	h.mu.Unlock()
	return nil
}

func (h *replicaHost) state() (mounts int, ticks []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.mounts, append([]string(nil), h.ticks...)
}

// engineProc is one engine process with its host.
type engineProc struct {
	base    string
	hc      *hostproto.Conn
	host    *replicaHost
	exited  chan struct{} // closed once the process exited, with waitErr
	waitErr error
}

// startProc runs the command with env added to its environment and sends
// ready: the engine, or ready's error.
func startProc(t *testing.T, env ...string) (*engineProc, error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	cmd := engineCmd(t, "--host-sock", sock, "--addr", "127.0.0.1:0")
	for _, kv := range cmd.Env {
		if !strings.HasPrefix(kv, "SERVER_") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &engineProc{host: &replicaHost{}, exited: make(chan struct{})}
	go func() { p.waitErr = cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		cmd.Process.Kill()
		<-p.exited
	})
	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	p.hc = hostproto.New(nc, hostproto.Serve(p.host))
	t.Cleanup(func() { p.hc.Close() })
	var ready struct{ Addr string }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := p.hc.Call(ctx, "ready", map[string]any{"manifest": json.RawMessage(replicasManifest), "caps": []string{"presence", "cache", "crons"}}, &ready); err != nil {
		return p, err
	}
	p.base = "http://" + ready.Addr
	return p, nil
}

const liveKey = "0123456789abcdef0123456789abcdef"

func TestCommandReplicas(t *testing.T) {
	srv, err := redisfake.Start("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	env := []string{"SERVER_RELAY=" + srv.URL(), "SERVER_LIVE_KEY=" + liveKey, "SERVER_REPLICAS=2"}
	a, err := startProc(t, env...)
	if err != nil {
		t.Fatalf("a's ready: %v", err)
	}
	b, err := startProc(t, env...)
	if err != nil {
		t.Fatalf("b's ready: %v", err)
	}
	ctx := context.Background()

	// a publish on a patches a page on b
	wsB := joinPage(t, b.base, "/")
	if err := a.hc.Call(ctx, "publish", map[string]any{"topic": "counts", "data": 5}, nil); err != nil {
		t.Fatal(err)
	}
	waitPatch(t, wsB, `class="count">5</p>`)

	// presence: each engine's list holds both engines' members
	roomA := joinPage(t, a.base, "/room?who=ada")
	roomB := joinPage(t, b.base, "/room?who=bob")
	waitPatch(t, roomA, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`)
	if _, html := get(t, b.base+"/room?who=cy"); !strings.Contains(html, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li><li data-vk-key="cy">cy</li>`) {
		waitPatch(t, roomB, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`)
	}

	// a cache purge on a drops b's entry: b's next load mounts again
	mounts := func() int { n, _ := b.host.state(); return n }
	get(t, b.base+"/cached")
	before := mounts()
	get(t, b.base+"/cached")
	if mounts() != before {
		t.Fatal("b's second load of /cached wasn't cached")
	}
	if err := a.hc.Call(ctx, "cache_purge", map[string]any{"tags": []string{"items"}}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for get(t, b.base+"/cached"); mounts() == before; get(t, b.base+"/cached") {
		if time.Now().After(deadline) {
			t.Fatal("b's entry outlived a's purge")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// crons: every second's tick runs on one engine
	time.Sleep(3500 * time.Millisecond)
	_, ta := a.host.state()
	_, tb := b.host.state()
	seen := map[string]bool{}
	for _, tick := range append(ta, tb...) {
		if seen[tick] {
			t.Fatalf("tick %s ran twice: a %v, b %v", tick, ta, tb)
		}
		seen[tick] = true
	}
	if len(seen) < 3 {
		t.Fatalf("ticks: a %v, b %v", ta, tb)
	}
	if srv.Published() == 0 {
		t.Fatal("nothing went through the relay")
	}
}

// Replicas without a relay fail ready, saying what to set; the engine
// exits 1.
func TestCommandReplicasNoRelay(t *testing.T) {
	p, err := startProc(t, "SERVER_REPLICAS=3")
	if err == nil || !strings.Contains(err.Error(), "server.replicas is 3, and no server.relay is set") {
		t.Fatalf("ready: %v", err)
	}
	select {
	case <-p.exited:
		var ee *exec.ExitError
		if !errors.As(p.waitErr, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("the engine exited: %v", p.waitErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the engine didn't exit")
	}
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

// joinPage loads a page and joins its live socket.
func joinPage(t *testing.T, base, path string) *websocket.Conn {
	t.Helper()
	code, html := get(t, base+path)
	m := tokenRe.FindStringSubmatch(html)
	if code != 200 || m == nil {
		t.Fatalf("%s: %d %s", path, code, html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	b, _ := json.Marshal(map[string]any{"type": "join", "ref": 1})
	if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	if r := read(t, ws, 5*time.Second); r == nil || r.Type != live.Render {
		t.Fatalf("join %s: %+v", path, r)
	}
	return ws
}

func read(t *testing.T, ws *websocket.Conn, wait time.Duration) *live.ServerMessage {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_, b, err := ws.Read(ctx)
	if err != nil {
		return nil
	}
	var m live.ServerMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

// waitPatch reads ws until a message's HTML holds want.
func waitPatch(t *testing.T, ws *websocket.Conn, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m := read(t, ws, time.Until(deadline))
		if m == nil {
			break
		}
		if strings.Contains(m.HTML, want) {
			return
		}
		for _, u := range m.Updates {
			if strings.Contains(u.HTML, want) {
				return
			}
		}
	}
	t.Fatalf("no patch with %s", want)
}
