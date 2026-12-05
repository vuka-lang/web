package hostengine

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/crontest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// stallHost is a test host whose ping can be made to go unanswered, as a
// host process wedged in a handler doesn't read its socket.
type stallHost struct {
	*testHost
	stalled atomic.Bool
	pings   atomic.Int32
}

func newStallHost(t *testing.T) *stallHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vko")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &stallHost{testHost: &testHost{Fake: hosttest.NewFake(hosttest.Behaviors()), sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	serve := hostproto.Serve(h.Fake)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
			if method == "ping" {
				h.pings.Add(1)
				if h.stalled.Load() {
					<-ctx.Done() // never answered while the connection lives
					return nil, ctx.Err()
				}
			}
			return serve(ctx, method, params)
		})
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h
}

func getResp(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// Readiness is the engine serving and its host answering a ping: it
// flips to 503 when the host stops answering, back to 200 once it
// answers again; liveness never asks the host. Neither sets a cookie,
// nor is stored by a cache, nor counts as a request.
func TestObserveHealthFlips(t *testing.T) {
	h := newStallHost(t)
	base, _, _ := startEngine(t, h.testHost, Config{Metrics: "/metrics"}, json.RawMessage(hosttest.AppManifest))

	ready := func() (int, healthReport, *http.Response) {
		res, body := getResp(t, base+"/healthz")
		var rep healthReport
		if err := json.Unmarshal([]byte(body), &rep); err != nil {
			t.Fatalf("health: %q: %v", body, err)
		}
		return res.StatusCode, rep, res
	}
	code, rep, res := ready()
	if code != 200 || rep.Status != "ok" || rep.Host == nil || rep.Host.Processes != 1 || rep.Host.Answering != 1 {
		t.Fatalf("ready: %d %+v", code, rep)
	}
	if res.Header.Get("Set-Cookie") != "" || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("health's headers: %v", res.Header)
	}

	// probes within healthFresh share one ping
	before := h.pings.Load()
	for range 5 {
		ready()
	}
	if n := h.pings.Load() - before; n != 0 {
		t.Fatalf("%d pings for probes within %v of one", n, healthFresh)
	}

	h.stalled.Store(true)
	time.Sleep(healthFresh)
	start := time.Now()
	code, rep, _ = ready()
	if code != http.StatusServiceUnavailable || rep.Status != "down" || rep.Host.Answering != 0 {
		t.Fatalf("a host not answering: %d %+v", code, rep)
	}
	if d := time.Since(start); d > healthPingTimeout+time.Second {
		t.Fatalf("the readiness check took %v", d)
	}
	if res, body := getResp(t, base+"/healthz/live"); res.StatusCode != 200 || !strings.Contains(body, `"ok"`) {
		t.Fatalf("liveness with the host stalled: %d %s", res.StatusCode, body)
	}

	h.stalled.Store(false)
	time.Sleep(healthFresh)
	if code, rep, _ = ready(); code != 200 || rep.Status != "ok" {
		t.Fatalf("the host answering again: %d %+v", code, rep)
	}

	// a POST isn't a probe
	if res, err := http.Post(base+"/healthz", "text/plain", nil); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST health: %v %v", res, err)
	}

	m := scrape(t, base+"/metrics")
	for k := range m {
		if strings.Contains(k, "healthz") || strings.Contains(k, `route="/metrics"`) {
			t.Fatalf("health or metrics counted as a request: %s", k)
		}
	}
}

// metricLine is one sample of the text format: name, labels, value.
var metricLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(?:[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\]|\\.)*",?)*\})? (-?[0-9.e+-]+|\+Inf|NaN)$`)

// scrape reads the metrics, checking every line parses and every sample's
// family declared its HELP and TYPE first: name+labels → value.
func scrape(t *testing.T, url string) map[string]float64 {
	t.Helper()
	res, body := getResp(t, url)
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("metrics: %d %v", res.StatusCode, res.Header)
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Fatal("metrics set a cookie")
	}
	out := map[string]float64{}
	typed := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		if f, ok := strings.CutPrefix(line, "# TYPE "); ok {
			name, typ, _ := strings.Cut(f, " ")
			typed[name] = typ
			continue
		}
		if strings.HasPrefix(line, "# HELP ") {
			continue
		}
		m := metricLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("a line that doesn't parse: %q", line)
		}
		fam := m[1]
		if typed[fam] == "" {
			for _, suf := range []string{"_bucket", "_sum", "_count"} {
				if b, ok := strings.CutSuffix(fam, suf); ok && typed[b] == "histogram" {
					fam = b
				}
			}
		}
		if typed[fam] == "" {
			t.Fatalf("%s before its TYPE", m[1])
		}
		v, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if _, dup := out[m[1]+m[2]]; dup {
			t.Fatalf("a sample twice: %s", m[1]+m[2])
		}
		out[m[1]+m[2]] = v
	}
	return out
}

// sum adds the samples of name whose labels contain every part.
func sum(m map[string]float64, name string, parts ...string) float64 {
	var n float64
	for k, v := range m {
		fam, labels, _ := strings.Cut(k, "{")
		if fam != name {
			continue
		}
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(labels, p)
		}
		if ok {
			n += v
		}
	}
	return n
}

// The metrics match a known workload: requests by route pattern (never
// a request's own path, nor its token), the host's calls as the host saw
// them, errors by code, live sockets, broadcasts and their fan-out.
func TestObserveMetricsWorkload(t *testing.T) {
	h := newTestHost(t)
	base, pc, _ := startEngine(t, h, Config{Metrics: "/metrics"}, json.RawMessage(hosttest.AppManifest))

	for range 3 {
		if code, _ := get(t, base+"/"); code != 200 {
			t.Fatal(code)
		}
	}
	for _, p := range []string{"/items/7?cat=toys&q=secret-query", "/items/8", "/nothing/secret-path"} {
		get(t, base+p)
	}
	ws, html := join(t, base, "/") // a 4th GET of /
	id := instanceID(t, html)
	for k := 2; k <= 6; k++ {
		send(t, ws, map[string]any{"type": "event", "ref": k, "target": id + ":Inc", "event": "click"})
		if m := must(t, ws); m.Error != "" {
			t.Fatal(m.Error)
		}
	}
	send(t, ws, map[string]any{"type": "event", "ref": 9, "target": id + ":Fail", "event": "click"})
	if m := must(t, ws); m.Error == "" {
		t.Fatalf("Fail: %+v", m)
	}
	feeds := make([]*websocket.Conn, 3)
	for i := range feeds {
		feeds[i], _ = join(t, base, "/feed/lobby")
	}
	if err := pc.Call(context.Background(), "publish", map[string]any{"topic": "feed", "data": map[string]any{"op": "add", "id": 1, "text": "hi"}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range feeds {
		must(t, c)
	}

	m := scrape(t, base+"/metrics")
	want := map[string]float64{
		`vuka_http_requests_total{route="/",method="GET",code="200"}`:            4,
		`vuka_http_requests_total{route="/feed/{room}",method="GET",code="200"}`: 3,
		`vuka_http_requests_total{route="other",method="GET",code="404"}`:        1,
		`vuka_http_request_duration_seconds_count{route="/",method="GET"}`:       4,
		`vuka_live_connections{transport="websocket"}`:                           4,
		`vuka_live_joined`:                4,
		`vuka_broadcast_deliveries_total`: 3,
		`vuka_host_call_errors_total{method="event",code="handler_failed"}`: 1,
		`vuka_host_processes`:                                                         1,
		`vuka_host_process_calls_in_flight{process="0"}`:                              0,
		`vuka_host_calls_waiting`:                                                     0,
		`vuka_cache_requests_total{cache="page",result="hit"}`:                        0,
		`vuka_http_request_duration_seconds_bucket{route="/",method="GET",le="+Inf"}`: 4,
	}
	for k, v := range want {
		if got, ok := m[k]; !ok || got != v {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, v)
		}
	}
	if n := sum(m, "vuka_http_requests_total", `route="/items/{id}"`); n != 2 {
		t.Errorf("/items/{id}: %v requests", n)
	}
	if n := sum(m, "vuka_broadcasts_total"); n < 1 {
		t.Errorf("broadcasts: %v", n)
	}
	// the live socket's upgrades are counted, never timed
	if n := sum(m, "vuka_http_requests_total", `route="/_vuka/live"`); n != 4 {
		t.Errorf("live sockets: %v requests", n)
	}
	if n := sum(m, "vuka_http_request_duration_seconds_count", `route="/_vuka/live"`); n != 0 {
		t.Errorf("live sockets timed: %v", n)
	}
	// the host's calls, as the host saw them
	for _, method := range []string{"mount", "event", "info"} {
		if got, seen := m[`vuka_host_calls_total{method="`+method+`"}`], len(h.CallsOf(method)); got != float64(seen) {
			t.Errorf("%s calls: %v counted, %d made", method, got, seen)
		}
		if n := m[`vuka_host_call_duration_seconds_count{method="`+method+`"}`]; n != m[`vuka_host_calls_total{method="`+method+`"}`] {
			t.Errorf("%s: %v timed of %v", method, n, m[`vuka_host_calls_total{method="`+method+`"}`])
		}
	}
	if got := m[`vuka_host_calls_total{method="event"}`]; got != 6 {
		t.Errorf("events: %v", got)
	}
	checkLabels(t, m)
}

// checkLabels fails on a label holding what a request carried: its own
// path, its query, a token.
func checkLabels(t *testing.T, m map[string]float64) {
	t.Helper()
	for k := range m {
		for _, bad := range []string{"secret", "?", "token", "/items/7", "/items/8", "lobby", "vk_visitor"} {
			if _, labels, _ := strings.Cut(k, "{"); strings.Contains(labels, bad) {
				t.Errorf("a label carries %q: %s", bad, k)
			}
		}
	}
}

// startProcsWith is startProcs with cfg's settings.
func startProcsWith(t *testing.T, h *procHost, n int, cfg Config) string {
	t.Helper()
	cfg.HostSock, cfg.Addr, cfg.Log = h.sock, "127.0.0.1:0", log.New(io.Discard, "", 0)
	done, ended := make(chan error, 1), make(chan struct{})
	go func() { done <- Run(context.Background(), cfg); close(ended) }()
	waitFor(t, "the engine's first connection", func() bool { return h.conn(0) != nil })
	first := h.conn(0)
	var res readyResult
	if err := first.Call(context.Background(), "ready", h.readyParams(), &res); err != nil {
		t.Fatalf("ready: %v", err)
	}
	var pr processesResult
	if err := first.Call(context.Background(), "processes", map[string]any{"count": n, "concurrency": 4}, &pr); err != nil {
		t.Fatal(err)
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
	return "http://" + res.Addr
}

// Under a host serving from 2 processes the counters are the engine's:
// every call counted once whichever process took it, the processes'
// calls split as they ran, readiness asking each, and metrics on an
// address of their own.
func TestObserveMetricsProcesses(t *testing.T) {
	h := newProcHost(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	maddr := ln.Addr().String()
	ln.Close()
	base := startProcsWith(t, h, 2, Config{Metrics: maddr})

	const pages, clicks = 4, 10
	var wg sync.WaitGroup
	for range pages {
		ws, html := join(t, base, "/")
		id := instanceID(t, html)
		wg.Go(func() {
			for k := 1; k <= clicks; k++ {
				b, _ := json.Marshal(map[string]any{"type": "event", "ref": k + 1, "target": id + ":Add", "event": "click", "args": []any{k}})
				if err := ws.Write(context.Background(), websocket.MessageText, b); err != nil {
					t.Error(err)
					return
				}
			}
			for range clicks {
				if m, err := recv(ws, 10*time.Second); err != nil || m.Error != "" {
					t.Error(err, m.Error)
					return
				}
			}
		})
	}
	wg.Wait()

	// the app's port doesn't serve them: they have an address of their own
	if code, _ := get(t, base+"/metrics"); code != 404 {
		t.Fatalf("/metrics on the app's port: %d", code)
	}
	m := scrape(t, "http://"+maddr+"/metrics")
	h.mu.Lock()
	byConn := map[int]int{}
	for k, v := range h.byConn {
		byConn[k] = v
	}
	h.mu.Unlock()
	if got := m[`vuka_host_calls_total{method="event"}`]; got != pages*clicks {
		t.Fatalf("events counted %v, want %d (the processes took %v)", got, pages*clicks, byConn)
	}
	if byConn[0] == 0 || byConn[1] == 0 {
		t.Fatalf("one process took every event: %v", byConn)
	}
	if got := m[`vuka_host_calls_total{method="mount"}`]; got != float64(len(h.fake.CallsOf("mount"))) || got != pages {
		t.Fatalf("mounts counted %v, made %d", got, len(h.fake.CallsOf("mount")))
	}
	for k, v := range map[string]float64{
		`vuka_host_processes`:                                         2,
		`vuka_host_processes_target`:                                  2,
		`vuka_host_process_concurrency`:                               4,
		`vuka_host_process_calls_in_flight{process="0"}`:              0,
		`vuka_host_process_calls_in_flight{process="1"}`:              0,
		`vuka_host_calls_waiting`:                                     0,
		`vuka_host_calls_queued`:                                      0,
		`vuka_http_requests_total{route="/",method="GET",code="200"}`: pages,
		`vuka_live_connections{transport="websocket"}`:                pages,
	} {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	checkLabels(t, m)

	res, body := getResp(t, base+"/healthz")
	if res.StatusCode != 200 || !strings.Contains(body, `"processes":2,"answering":2`) {
		t.Fatalf("health over 2 processes: %d %s", res.StatusCode, body)
	}
}

// Metrics off: nothing wraps the host's calls or the requests, and
// /metrics is the app's (a 404); health off leaves /healthz to the app.
func TestObserveOff(t *testing.T) {
	h := newTestHost(t)
	base, _, _ := startEngine(t, h, Config{Health: "off"}, json.RawMessage(hosttest.AppManifest))
	for _, p := range []string{"/metrics", "/healthz"} {
		if code, _ := get(t, base+p); code != 404 {
			t.Fatalf("%s: %d", p, code)
		}
	}
	a, b := net.Pipe()
	defer b.Close()
	conn := hostproto.New(a, nil)
	defer conn.Close()
	e := &engine{}
	e.base = e.caller(conn)
	if _, ok := e.hostCaller().(*hostproto.Pool); !ok {
		t.Fatal("the host's calls are wrapped with metrics off")
	}
}

func TestObserveSettings(t *testing.T) {
	for _, c := range []struct {
		health, metrics string
		want            obsSettings
		err             string
	}{
		{"", "", obsSettings{health: "/healthz"}, ""},
		{"off", "", obsSettings{}, ""},
		{"/_health", "true", obsSettings{health: "/_health", metricsPath: "/metrics"}, ""},
		{"", "/internal/metrics", obsSettings{health: "/healthz", metricsPath: "/internal/metrics"}, ""},
		{"", ":9100", obsSettings{health: "/healthz", metricsAddr: ":9100"}, ""},
		{"", "127.0.0.1:9100", obsSettings{health: "/healthz", metricsAddr: "127.0.0.1:9100"}, ""},
		{"healthz", "", obsSettings{}, "begins with /"},
		{"/_vuka/health", "", obsSettings{}, "under the engine's"},
		{"/a/../b", "", obsSettings{}, "clean path"},
		{"", "/healthz", obsSettings{}, "the health endpoint"},
		{"", "/healthz/live", obsSettings{}, "the health endpoint"},
		{"", "metrics", obsSettings{}, "neither a path nor an address"},
	} {
		got, err := observeSettings(Config{Health: c.health, Metrics: c.metrics}, false)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q %q: %v, want an error with %q", c.health, c.metrics, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q %q: %+v %v, want %+v", c.health, c.metrics, got, err, c.want)
		}
	}
}

// A manifest route at the health path keeps it: the engine's isn't served.
func TestObserveAppTakesPath(t *testing.T) {
	m, err := host.DecodeManifest([]byte(strings.Replace(hosttest.AppManifest, `"/items/{id}"`, `"/healthz"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	var logs syncBuf
	e := &engine{cfg: Config{Metrics: "/metrics"}, logf: log.New(&logs, "", 0).Printf}
	o, err := newObserver(e, m, false)
	if err != nil {
		t.Fatal(err)
	}
	if o.set.health != "" || !strings.Contains(logs.String(), "the app serves /healthz itself") {
		t.Fatalf("health %q; logs %q", o.set.health, logs.String())
	}
	rs := newRouteSet(m)
	for path, want := range map[string]string{"/": "/", "/feed/x?y=1": "/feed/{room}", "/healthz": "/healthz", "/_vuka/live?t=abc": "/_vuka/live", "/_vuka/live.js": "/_vuka/", "/x/y": otherRoute} {
		r, _ := http.NewRequest("GET", "http://e"+path, nil)
		if got := rs.label(r); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

// The caches' lookups are counted: a cached page's second load is a hit
// (no host call), the shared cache's get after its set too.
func TestObserveCaches(t *testing.T) {
	base, ch, pc := startCache(t, Config{Metrics: "/metrics"})
	for range 3 {
		if code, _ := get(t, base+"/"); code != 200 {
			t.Fatal(code)
		}
	}
	kvGet(t, pc, "k")
	kvSet(t, pc, "k", 1, 60)
	kvGet(t, pc, "k")
	m := scrape(t, base+"/metrics")
	for k, v := range map[string]float64{
		`vuka_cache_requests_total{cache="page",result="hit"}`: 2,
		`vuka_cache_requests_total{cache="kv",result="miss"}`:  1,
		`vuka_cache_requests_total{cache="kv",result="hit"}`:   1,
		`vuka_cache_entries{cache="kv"}`:                       1,
		`vuka_host_calls_total{method="mount"}`:                float64(ch.count("mount Counter")),
	} {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if m[`vuka_cache_requests_total{cache="page",result="miss"}`] < 1 {
		t.Errorf("page misses: %v", m[`vuka_cache_requests_total{cache="page",result="miss"}`])
	}
}

// Cron runs are counted by cron and outcome.
func TestObserveCrons(t *testing.T) {
	testCronClock = crontest.NewClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)) // only run_cron runs them
	t.Cleanup(func() { testCronClock = nil })
	slogTo(t)
	h, ch := newCronHost(t)
	base, pc, _, _ := startEngineReady(t, h, Config{Metrics: "/metrics"}, map[string]any{"manifest": cronManifest(t, twoCrons), "caps": []string{"crons"}})
	for _, name := range []string{"sweep", "sweep", "fail"} {
		pc.Call(context.Background(), "run_cron", map[string]any{"name": name}, nil)
		ch.next(t)
	}
	m := scrape(t, base+"/metrics")
	for k, v := range map[string]float64{
		`vuka_cron_runs_total{cron="sweep",outcome="ok"}`:                  2,
		`vuka_cron_runs_total{cron="fail",outcome="error"}`:                1,
		`vuka_host_call_errors_total{method="cron",code="handler_failed"}`: 1,
	} {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
}
