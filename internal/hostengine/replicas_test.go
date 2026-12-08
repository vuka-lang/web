package hostengine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/crontest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
)

// Replicas (#186): two engines in this process sharing a backend — the
// memory one below, and the fake Redis — each with its host. A publish on
// one patches the other's pages; presence lists hold both engines'
// members; cache_purge and cache_delete reach the other's caches; a
// cron's tick runs once; a page one engine rendered joins the other; the
// settings' errors fail ready.

const replicaManifest = `{"v":0,"name":"rep",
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
 "crons":[{"name":"beat","spec":"@every 1m"}]}`

var replicaCaps = []string{"presence", "cache", "crons"}

// repHost is one engine's host: Counter subscribes to "counts" and adds
// what it hears; Room tracks its visitor on "lobby"; Plain shows its
// mount's number; crons are recorded.
type repHost struct {
	name   string
	mounts atomic.Int64
	mu     sync.Mutex
	ticks  []string
	infos  []host.InfoRequest
}

func (h *repHost) Mount(_ context.Context, req host.MountRequest) (host.MountResult, error) {
	n := h.mounts.Add(1)
	st := map[string]any{}
	for k, v := range req.State {
		st[k] = v
	}
	switch req.Component {
	case "Counter":
		st["count"] = 0
		return host.MountResult{State: st, Subscribe: []string{"counts"}}, nil
	case "Room":
		return host.MountResult{State: st, Subscribe: []string{"lobby"}, Track: []host.Track{{Topic: "lobby", Key: fmt.Sprint(st["who"]), Meta: map[string]any{"on": h.name}}}}, nil
	}
	st["m"] = n
	return host.MountResult{State: st}, nil
}

func (h *repHost) Event(_ context.Context, req host.EventRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (h *repHost) Info(_ context.Context, req host.InfoRequest) (host.StateResult, error) {
	h.mu.Lock()
	h.infos = append(h.infos, req)
	h.mu.Unlock()
	st := map[string]any{}
	for k, v := range req.State {
		st[k] = v
	}
	if req.Component == "Counter" {
		var n float64
		if err := json.Unmarshal(mustJSON(req.Data), &n); err != nil {
			return host.StateResult{}, err
		}
		c, _ := st["count"].(float64)
		st["count"] = c + n
	}
	return host.StateResult{State: st}, nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (h *repHost) Unmount(context.Context, host.UnmountRequest) error { return nil }

func (h *repHost) Cron(_ context.Context, req hostproto.CronRequest) error {
	h.mu.Lock()
	h.ticks = append(h.ticks, req.Tick)
	h.mu.Unlock()
	return nil
}

func (h *repHost) tickList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ticks...)
}

// serveHost listens on a unix socket for one engine and serves b on it.
func serveHost(t *testing.T, b host.HostBridge) *testHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(b))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h
}

// memBus is an in-process backend: a channel whose subscribers each get
// every message in order, and keys.
type memBus struct {
	mu   sync.Mutex
	subs map[int]chan []byte
	next int
	keys map[string]time.Time
}

var memBuses sync.Map // URL → *memBus

func init() {
	testBackends["memory"] = func(rawURL, _ string) backend {
		b, _ := memBuses.LoadOrStore(rawURL, &memBus{subs: map[int]chan []byte{}, keys: map[string]time.Time{}})
		return b.(*memBus)
	}
}

func (b *memBus) publish(_ context.Context, payload []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, ch := range b.subs {
		ch <- payload
	}
	return nil
}

func (b *memBus) subscribe(ctx context.Context, subscribed func(), deliver func([]byte)) error {
	ch := make(chan []byte, 4096)
	b.mu.Lock()
	id := b.next
	b.next++
	b.subs[id] = ch
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.subs, id)
		b.mu.Unlock()
	}()
	subscribed()
	for {
		select {
		case <-ctx.Done():
			return nil
		case m := <-ch:
			deliver(m)
		}
	}
}

func (b *memBus) claim(_ context.Context, key string, ttl time.Duration) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if exp, ok := b.keys[key]; ok && time.Now().Before(exp) {
		return false, nil
	}
	b.keys[key] = time.Now().Add(ttl)
	return true, nil
}

func (b *memBus) close() {}

const testLiveKey = "0123456789abcdef0123456789abcdef"

// replica is one engine of the pair: its address, its host's end of the
// socket, and its host.
type replica struct {
	base string
	hc   *hostproto.Conn
	host *repHost
}

func startReplica(t *testing.T, name, relay string) replica {
	t.Helper()
	rh := &repHost{name: name}
	h := serveHost(t, rh)
	base, hc, _, _ := startEngineReady(t, h, Config{Relay: relay, LiveKey: testLiveKey},
		map[string]any{"manifest": json.RawMessage(replicaManifest), "caps": replicaCaps})
	return replica{base: base, hc: hc, host: rh}
}

// relayURL is the test's own memory backend, shared by its engines.
func relayURL(t *testing.T) string {
	if u, ok := relayURLs.Load(t); ok {
		return u.(string)
	}
	u := fmt.Sprintf("memory://%s-%d", t.Name(), relaySeq.Add(1))
	relayURLs.Store(t, u)
	return u
}

var (
	relayURLs sync.Map
	relaySeq  atomic.Int64
)

func TestReplicasPublish(t *testing.T) {
	a, b := startReplica(t, "a", relayURL(t)), startReplica(t, "b", relayURL(t))
	wsA, _ := join(t, a.base, "/")
	wsB, _ := join(t, b.base, "/")
	if err := a.hc.Call(context.Background(), "publish", map[string]any{"topic": "counts", "data": 5}, nil); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]*websocket.Conn{"a": wsA, "b": wsB} {
		if m := must(t, ws); m.Type != live.PatchMsg || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `class="count">5</p>`) {
			t.Fatalf("%s's page after a's publish: %+v", name, m)
		}
	}
	// and the other way, the message as JSON on both
	if err := b.hc.Call(context.Background(), "publish", map[string]any{"topic": "counts", "data": 2}, nil); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]*websocket.Conn{"a": wsA, "b": wsB} {
		if m := must(t, ws); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `class="count">7</p>`) {
			t.Fatalf("%s's page after b's publish: %+v", name, m)
		}
	}
}

// A page one engine rendered joins the other (the shared live key): its
// route mounts afresh there.
func TestReplicasLiveKey(t *testing.T) {
	a, b := startReplica(t, "a", relayURL(t)), startReplica(t, "b", relayURL(t))
	_, html := get(t, a.base+"/")
	m := tokenRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no token: %s", html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(b.base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: map[string][]string{"Origin": {b.base}}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "join", "ref": 1})
	if r := must(t, ws); r.Type != live.Render || !strings.Contains(r.HTML, `class="count">0</p>`) {
		t.Fatalf("a's page joining b: %+v", r)
	}
	if b.host.mounts.Load() != 1 {
		t.Fatalf("b mounted %d times", b.host.mounts.Load())
	}
}

func TestReplicasPresence(t *testing.T) {
	a, b := startReplica(t, "a", relayURL(t)), startReplica(t, "b", relayURL(t))
	wsA, htmlA := join(t, a.base, "/room?who=ada")
	if !strings.Contains(htmlA, `<li data-vk-key="ada">ada</li>`) {
		t.Fatalf("ada's room: %s", htmlA)
	}
	wsB, htmlB := join(t, b.base, "/room?who=bob")
	// bob's engine lists ada once it heard of her: at once, or with the
	// patch of the statement that follows
	if !strings.Contains(htmlB, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`) {
		waitPatch(t, wsB, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`)
	}
	waitPatch(t, wsA, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`)
	// the diff reached ada's host as an info call, as a local one does
	waitFor(t, "a's host told of bob", func() bool {
		a.host.mu.Lock()
		defer a.host.mu.Unlock()
		for _, in := range a.host.infos {
			if in.Presence != nil && len(in.Presence.Joins["bob"].Metas) == 1 {
				return true
			}
		}
		return false
	})
	// bob leaves: ada's list drops him
	wsB.Close(websocket.StatusNormalClosure, "")
	waitPatch(t, wsA, `class="online"><li data-vk-key="ada">ada</li></ul>`)
}

// An engine that stops says so: the other drops its members at once.
func TestReplicasPresenceBye(t *testing.T) {
	a := startReplica(t, "a", relayURL(t))
	rh := &repHost{name: "b"}
	h := serveHost(t, rh)
	baseB, hcB, doneB, _ := startEngineReady(t, h, Config{Relay: relayURL(t), LiveKey: testLiveKey},
		map[string]any{"manifest": json.RawMessage(replicaManifest), "caps": replicaCaps})
	wsA, _ := join(t, a.base, "/room?who=ada")
	join(t, baseB, "/room?who=bob")
	waitPatch(t, wsA, `<li data-vk-key="ada">ada</li><li data-vk-key="bob">bob</li>`)
	if err := hcB.Call(context.Background(), "stop", nil, nil); err != nil {
		t.Fatal(err)
	}
	<-doneB
	waitPatch(t, wsA, `class="online"><li data-vk-key="ada">ada</li></ul>`)
}

// An engine not heard from for presenceTTL leaves with its members.
func TestReplicasPresenceExpiry(t *testing.T) {
	presenceEvery, presenceTTL = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { presenceEvery, presenceTTL = 10*time.Second, 30*time.Second })
	a := startReplica(t, "a", relayURL(t))
	wsA, _ := join(t, a.base, "/room?who=ada")
	// a silent engine's statement, then nothing
	r := &replicas{origin: "elsewhere"}
	r.queue = make(chan envelope, 1)
	r.send(envelope{Kind: kindPresence, Full: true, Presence: map[string][]host.PresenceEntry{"lobby": {{Key: "zed", Metas: []any{"x"}}}}})
	b, _ := json.Marshal(<-r.queue)
	bus, _ := memBuses.Load(relayURL(t))
	bus.(*memBus).publish(context.Background(), b)
	waitPatch(t, wsA, `<li data-vk-key="ada">ada</li><li data-vk-key="zed">zed</li>`)
	waitPatch(t, wsA, `class="online"><li data-vk-key="ada">ada</li></ul>`)
}

// cache_purge on one engine drops the other's page cache entries tagged
// with its tags; a publish on a tag does too; cache_delete forgets the
// other's key; values stay each engine's.
func TestReplicasCachePurge(t *testing.T) {
	a, b := startReplica(t, "a", relayURL(t)), startReplica(t, "b", relayURL(t))
	page := func(r replica) string {
		_, html := get(t, r.base+"/cached")
		return html
	}
	page(b)
	if page(b); b.host.mounts.Load() != 1 {
		t.Fatalf("b's second load wasn't cached: %d mounts", b.host.mounts.Load())
	}
	var res purgeResult
	if err := a.hc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"items"}}, &res); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b's entry purged", func() bool { page(b); return b.host.mounts.Load() == 2 })
	// a publish on the tag, from a
	if err := a.hc.Call(context.Background(), "publish", map[string]any{"topic": "items", "data": nil}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b's entry purged by the publish", func() bool { page(b); return b.host.mounts.Load() == 3 })

	// the shared cache: a's set stays a's; a's delete reaches b
	set := func(r replica, v string) {
		if err := r.hc.Call(context.Background(), "cache_set", map[string]any{"key": "k", "value": v}, nil); err != nil {
			t.Fatal(err)
		}
	}
	getKV := func(r replica) kvGetResult {
		var g kvGetResult
		if err := r.hc.Call(context.Background(), "cache_get", map[string]any{"key": "k"}, &g); err != nil {
			t.Fatal(err)
		}
		return g
	}
	set(a, `"from a"`)
	if g := getKV(b); g.Hit {
		t.Fatalf("b holds a's value: %s", g.Value)
	}
	set(b, `"from b"`)
	if err := a.hc.Call(context.Background(), "cache_delete", map[string]any{"key": "k"}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "b's key forgotten", func() bool { return !getKV(b).Hit })
}

// Two engines scheduling one cron on one clock: each tick runs once.
func TestReplicasCronOnce(t *testing.T) {
	clock := crontest.NewClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	testCronClock = clock
	t.Cleanup(func() { testCronClock = nil })
	apps := make(chan *web.App, 2)
	testCronApp = func(a *web.App) { apps <- a }
	t.Cleanup(func() { testCronApp = nil })
	a, b := startReplica(t, "a", relayURL(t)), startReplica(t, "b", relayURL(t))
	appA, appB := <-apps, <-apps
	if !clock.WaitTimers(2) {
		t.Fatal("the schedulers aren't waiting")
	}
	for range 5 {
		clock.Advance(time.Minute)
		waitFor(t, "the tick run", func() bool {
			return len(a.host.tickList())+len(b.host.tickList()) >= int(clock.Now().Sub(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))/time.Minute)
		})
		crontest.Wait(appA)
		crontest.Wait(appB)
		if !clock.WaitTimers(2) {
			t.Fatal("the schedulers stopped waiting")
		}
	}
	all := append(a.host.tickList(), b.host.tickList()...)
	seen := map[string]bool{}
	for _, tick := range all {
		if seen[tick] {
			t.Fatalf("tick %s ran twice: a %v, b %v", tick, a.host.tickList(), b.host.tickList())
		}
		seen[tick] = true
	}
	if len(all) != 5 {
		t.Fatalf("ticks: a %v, b %v", a.host.tickList(), b.host.tickList())
	}
}

// The settings' errors fail ready, each naming what to set.
func TestReplicasSettings(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{Replicas: 3}, "server.replicas is 3, and no server.relay is set"},
		{Config{Relay: "memory://x"}, "server.relay is set, and server.live_key isn't"},
		{Config{Relay: "memory://x", LiveKey: "short"}, "server.live_key is 5 bytes: a key signing join tokens is at least 32"},
		{Config{Relay: "http://cache", LiveKey: testLiveKey}, `server.relay: http://cache: the scheme is "http", not redis or rediss`},
		{Config{Replicas: -1}, "server.replicas is -1"},
	} {
		h := serveHost(t, &repHost{})
		_, err := readyErr(t, h, tc.cfg)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.cfg, err, tc.want)
		}
	}
	// a relay nobody answers
	h := serveHost(t, &repHost{})
	if _, err := readyErr(t, h, Config{Relay: "redis://127.0.0.1:1", LiveKey: testLiveKey}); err == nil || !strings.Contains(err.Error(), "server.relay: connecting to redis://127.0.0.1:1") {
		t.Errorf("an unreachable relay: %v", err)
	}
}

// readyErr runs an engine with cfg against h and returns ready's error.
func readyErr(t *testing.T, h *testHost, cfg Config) (readyResult, error) {
	t.Helper()
	cfg.HostSock, cfg.Addr = h.sock, "127.0.0.1:0"
	cfg.Log = testLog(t)
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	var pc *hostproto.Conn
	select {
	case pc = <-h.conn:
	case err := <-done:
		t.Fatalf("the engine ended: %v", err)
	}
	var res readyResult
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(replicaManifest), "caps": replicaCaps}, &res)
	if err == nil {
		pc.Close()
	}
	<-done
	return res, err
}

func testLog(t *testing.T) *log.Logger { return log.New(testWriter{t}, "", 0) }

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Logf("engine: %s", strings.TrimSpace(string(b)))
	return len(b), nil
}

// The real backend: two engines on the fake Redis, a publish crossing.
func TestReplicasRedis(t *testing.T) {
	srv, err := redisfake.Start("pw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	a, b := startReplica(t, "a", srv.URL()), startReplica(t, "b", srv.URL())
	wsB, _ := join(t, b.base, "/")
	if err := a.hc.Call(context.Background(), "publish", map[string]any{"topic": "counts", "data": 3}, nil); err != nil {
		t.Fatal(err)
	}
	if m := must(t, wsB); len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `class="count">3</p>`) {
		t.Fatalf("b's page: %+v", m)
	}
	// the cron lock: a tick claimed once among engines
	tick := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, want := range []bool{true, false} {
		be, err := dialBackend(context.Background(), srv.URL(), "vuka:rep")
		if err != nil {
			t.Fatal(err)
		}
		defer be.close()
		if ok, err := (cronLock{&replicas{b: be, prefix: "vuka:rep:"}}).Claim(context.Background(), "beat", tick); err != nil || ok != want {
			t.Fatalf("claim #%d: %v %v", i, ok, err)
		}
	}
	if keys := srv.Keys(); len(keys) != 1 || keys[0] != "vuka:rep:cron:beat:2026-01-01T00:00:00Z" {
		t.Fatalf("keys %q", keys)
	}
}

// waitPatch reads ws until a patch's HTML holds want.
func waitPatch(t *testing.T, ws *websocket.Conn, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m, err := recv(ws, time.Until(deadline))
		if err != nil {
			break
		}
		for _, u := range m.Updates {
			if strings.Contains(u.HTML, want) {
				return
			}
		}
		if strings.Contains(m.HTML, want) {
			return
		}
	}
	t.Fatalf("no patch with %s", want)
}
