package hostengine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/obshook"
	"github.com/vuka-lang/web/v2/internal/stophook"
)

// Production observability (#227): a health endpoint a load balancer
// probes, Prometheus metrics, both served by the engine, never by the
// host.
//
//   - [server] health (default "/healthz"): GET <health> is readiness —
//     the engine serving and its host answering a ping within
//     healthPingTimeout, the JSON a Go app's ormweb health route answers
//     ({"status": "ok" | "degraded" | "down"}, 503 when down); GET
//     <health>/live is liveness — the engine serving, no host call. Both
//     are answered before the app: no session cookie, no compression, no
//     request log, no page cache, not counted in the request metrics.
//   - [server] metrics (default off): the Prometheus text format, at a
//     path of the app's port ("/metrics", or true for it) or at /metrics
//     of an address of its own (":9100"), which keeps them off the public
//     port. Off, nothing is recorded: no wrapper on the requests, the host
//     calls or the caches.
//
// Every counter is the engine's: a host serving from N processes is
// counted once, by the engine scheduling its calls.

// The keys, under server.
const (
	keyHealth  = "server.health"
	keyMetrics = "server.metrics"
)

const (
	// defaultHealth is the health path when [server] health isn't set, as
	// a Go app's ormweb serves its own.
	defaultHealth = "/healthz"
	// defaultMetrics is the metrics path for metrics = true, and the one an
	// address of their own serves them at.
	defaultMetrics = "/metrics"
	// healthPingTimeout bounds a readiness check's ping of the host;
	// healthFresh is how long its answer serves later probes, so probes
	// from several balancers make one ping.
	healthPingTimeout = 750 * time.Millisecond
	healthFresh       = time.Second
)

// obsSettings are where health and metrics are served.
type obsSettings struct {
	health      string // the health path; "" none
	metricsPath string // the metrics path on the app's port; ""
	metricsAddr string // the metrics listener's own address; ""
}

// observeSettings reads health and metrics: cfg's (the flags) when set,
// else, for an app reading configuration, its [server] table's.
func observeSettings(cfg Config, hosted bool) (obsSettings, error) {
	var s obsSettings
	hv, hwhere, err := obsValue(cfg.Health, "--health", keyHealth, hosted)
	if err != nil {
		return s, err
	}
	if hv == nil {
		hv = defaultHealth
	}
	if s.health, err = parseHealth(hv, hwhere); err != nil {
		return s, err
	}
	mv, mwhere, err := obsValue(cfg.Metrics, "--metrics", keyMetrics, hosted)
	if err != nil {
		return s, err
	}
	if s.metricsPath, s.metricsAddr, err = parseMetrics(mv, mwhere); err != nil {
		return s, err
	}
	if s.metricsPath != "" && s.health != "" && (s.metricsPath == s.health || s.metricsPath == s.health+"/live") {
		return s, fmt.Errorf("%s (%s) is %q, which the health endpoint (%s) serves: give the metrics another path", keyMetrics, mwhere, s.metricsPath, keyHealth)
	}
	return s, nil
}

// obsValue is a setting's raw value and where it was set: the flag's when
// given, else the configuration's; nil when neither sets it.
func obsValue(flag, flagName, key string, hosted bool) (any, string, error) {
	if flag != "" {
		return flag, flagName, nil
	}
	if !hosted {
		return nil, "", nil
	}
	v, ok, err := setting(key, reflect.TypeFor[any]())
	if err != nil || !ok {
		return nil, "", err
	}
	return v, settingFrom(key, false, ""), nil
}

func parseHealth(v any, where string) (string, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return defaultHealth, nil
		}
		return "", nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" || strings.EqualFold(s, "off") || strings.EqualFold(s, "false") {
			return "", nil
		}
		if strings.EqualFold(s, "true") {
			return defaultHealth, nil
		}
		if err := checkObsPath(s); err != nil {
			return "", fmt.Errorf("%s (%s): %v; or false for none", keyHealth, where, err)
		}
		return s, nil
	}
	return "", fmt.Errorf("%s (%s): a path (%q, the default), or false for none", keyHealth, where, defaultHealth)
}

func parseMetrics(v any, where string) (pathOnPort, addr string, err error) {
	bad := func(why string) (string, string, error) {
		return "", "", fmt.Errorf("%s (%s): %s: a path of the app's port (%q, or true for it), an address of their own (\":9100\"), or false for none", keyMetrics, where, why, defaultMetrics)
	}
	switch x := v.(type) {
	case nil:
		return "", "", nil
	case bool:
		if x {
			return defaultMetrics, "", nil
		}
		return "", "", nil
	case string:
		s := strings.TrimSpace(x)
		switch {
		case s == "" || strings.EqualFold(s, "off") || strings.EqualFold(s, "false"):
			return "", "", nil
		case strings.EqualFold(s, "true"):
			return defaultMetrics, "", nil
		case strings.HasPrefix(s, "/"):
			if err := checkObsPath(s); err != nil {
				return bad(err.Error())
			}
			return s, "", nil
		}
		if _, port, err := net.SplitHostPort(s); err != nil || port == "" {
			return bad(fmt.Sprintf("%q is neither a path nor an address", s))
		}
		return "", s, nil
	}
	return bad(fmt.Sprintf("%v", v))
}

// checkObsPath refuses a path the engine can't answer at: not clean,
// with a query, or under its own /_vuka/.
func checkObsPath(p string) error {
	switch {
	case !strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q is not a path: it begins with /", p)
	case strings.ContainsAny(p, "?#") || path.Clean(p) != p || p == "/":
		return fmt.Errorf("%q is not a clean path of its own", p)
	case p == "/_vuka" || strings.HasPrefix(p, "/_vuka/"):
		return fmt.Errorf("%q is under the engine's /_vuka/", p)
	}
	return nil
}

// observer serves health and metrics, and holds the counters metrics
// read. nil when both are off.
type observer struct {
	e       *engine
	set     obsSettings
	metrics bool         // metrics are on: the counters are recorded
	routes  *routeSet    // the requests' route labels
	srv     *http.Server // the metrics' own listener's; nil

	stopping atomic.Bool

	httpSeries sync.Map            // httpKey → *atomic.Uint64, httpDurKey → *histogram
	callSeries sync.Map            // method → *callSeries
	callErrs   sync.Map            // [2]string{method, code} → *atomic.Uint64
	cronRuns   sync.Map            // [2]string{name, outcome} → *atomic.Uint64
	cache      [2][2]atomic.Uint64 // [pageCacheKind|kvCacheKind][miss, hit]

	ping pingState
}

// The caches' kinds, cacheResult's first argument.
const (
	pageCacheKind = 0
	kvCacheKind   = 1
)

// newObserver is m's observer, nil when health and metrics are both off.
// A manifest route or endpoint at the health or metrics path keeps it:
// the engine's endpoint isn't served there, and the start says so.
func newObserver(e *engine, m *host.Manifest, hosted bool) (*observer, error) {
	set, err := observeSettings(e.cfg, hosted)
	if err != nil {
		return nil, err
	}
	o := &observer{e: e, set: set, metrics: set.metricsPath != "" || set.metricsAddr != "", routes: newRouteSet(m)}
	if p := o.set.health; p != "" && (o.routes.taken(p) || o.routes.taken(p+"/live")) {
		e.logf("the app serves %s itself: the engine's health endpoint (%s) isn't served", p, keyHealth)
		o.set.health = ""
	}
	if p := o.set.metricsPath; p != "" && o.routes.taken(p) {
		e.logf("the app serves %s itself: the engine's metrics (%s) aren't served there", p, keyMetrics)
		o.set.metricsPath = ""
	}
	if o.set.health == "" && !o.metrics {
		return nil, nil
	}
	return o, nil
}

// listen starts the metrics' own listener, when they have an address.
func (o *observer) listen() error {
	if o == nil || o.set.metricsAddr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", o.set.metricsAddr)
	if err != nil {
		return fmt.Errorf("%s: %w", keyMetrics, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+defaultMetrics, o.serveMetrics)
	o.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go o.srv.Serve(ln)
	o.e.logf("metrics on http://%s%s", ln.Addr(), defaultMetrics)
	return nil
}

// close ends the serving: readiness answers down, the metrics' listener
// closes.
func (o *observer) close() {
	if o == nil {
		return
	}
	o.stopping.Store(true)
	if o.srv != nil {
		o.srv.Close()
	}
}

// wrap answers health and metrics before h, and records h's requests
// when metrics are on.
func (o *observer) wrap(h http.Handler) http.Handler {
	if o == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if hp := o.set.health; hp != "" && strings.HasPrefix(p, hp) && (len(p) == len(hp) || p[len(hp):] == "/live") {
			o.serveHealth(w, r, len(p) > len(hp))
			return
		}
		if o.set.metricsPath != "" && p == o.set.metricsPath {
			o.serveMetrics(w, r)
			return
		}
		if !o.metrics {
			h.ServeHTTP(w, r)
			return
		}
		o.observe(h, w, r)
	})
}

// -- health -------------------------------------------------------------

// healthReport is the health endpoint's JSON: a Go app's ormweb status
// words, and the host's processes.
type healthReport struct {
	Status string      `json:"status"` // ok, degraded (some processes not answering), down
	Host   *hostHealth `json:"host,omitempty"`
}

type hostHealth struct {
	Processes int `json:"processes"` // the connections the engine holds to its host
	Answering int `json:"answering"` // those that answered the ping in time
}

type pingState struct {
	mu     sync.Mutex
	at     time.Time
	last   hostHealth
	flight chan struct{}
}

func (o *observer) serveHealth(w http.ResponseWriter, r *http.Request, live bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rep healthReport
	switch {
	case o.stopping.Load():
		rep.Status = "down"
	case live:
		rep.Status = "ok"
	default:
		hh := o.hostHealth(r.Context())
		rep.Host = &hh
		switch {
		case hh.Answering == 0:
			rep.Status = "down"
		case hh.Answering < hh.Processes:
			rep.Status = "degraded"
		default:
			rep.Status = "ok"
		}
	}
	code := http.StatusOK
	if rep.Status == "down" {
		code = http.StatusServiceUnavailable
	}
	writeUncached(w, "application/json", code)
	if r.Method == http.MethodGet {
		json.NewEncoder(w).Encode(rep)
	}
}

// writeUncached starts a health or metrics response: never stored by a
// cache in between, never setting a cookie.
func writeUncached(w http.ResponseWriter, contentType string, code int) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
}

// hostHealth pings every connection to the host, at most once per
// healthFresh: concurrent probes wait for the ping in flight, later ones
// take its answer while it is fresh.
func (o *observer) hostHealth(ctx context.Context) hostHealth {
	ps := &o.ping
	for {
		ps.mu.Lock()
		if !ps.at.IsZero() && time.Since(ps.at) < healthFresh {
			hh := ps.last
			ps.mu.Unlock()
			return hh
		}
		if ps.flight != nil {
			wait := ps.flight
			ps.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return hostHealth{}
			}
		}
		ps.flight = make(chan struct{})
		ps.mu.Unlock()
		hh := o.pingHost()
		ps.mu.Lock()
		ps.at, ps.last = time.Now(), hh
		close(ps.flight)
		ps.flight = nil
		ps.mu.Unlock()
		return hh
	}
}

// pingHost sends ping over each connection at once — not through the
// pool's queue, so a busy host isn't a down one — and counts those
// answering within healthPingTimeout. Any reply answers: a host
// predating ping replies unknown_method.
func (o *observer) pingHost() hostHealth {
	p := o.e.procs.pool
	if p == nil {
		return hostHealth{}
	}
	conns := p.Conns()
	ctx, cancel := context.WithTimeout(context.Background(), healthPingTimeout)
	defer cancel()
	var answering atomic.Int32
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(func() {
			err := c.Call(ctx, "ping", struct{}{}, nil)
			var he *host.Error
			if err == nil || errors.As(err, &he) {
				answering.Add(1)
			}
		})
	}
	wg.Wait()
	return hostHealth{Processes: len(conns), Answering: int(answering.Load())}
}

// -- the requests -------------------------------------------------------

// routeSet labels a request with what served it: a manifest route's or
// endpoint's path as written, the engine's live endpoint, the engine's
// other paths, else "other" (a static file, a path nothing serves) — a
// bounded set, never a request's own path, which may carry an id or a
// token.
type routeSet struct {
	mux    *http.ServeMux
	labels []string
}

type routeLabel int

func (routeLabel) ServeHTTP(http.ResponseWriter, *http.Request) {}

const otherRoute = "other"

func newRouteSet(m *host.Manifest) *routeSet {
	rs := &routeSet{mux: http.NewServeMux()}
	add := func(pattern, label string) {
		defer func() { recover() }() // a pattern the router refuses: its requests are "other"
		rs.mux.Handle(pattern, routeLabel(len(rs.labels)))
		rs.labels = append(rs.labels, label)
	}
	add("/_vuka/live", "/_vuka/live")
	add("/_vuka/", "/_vuka/")
	for _, r := range m.Routes {
		add("GET "+muxPattern(r.Path), r.Path)
	}
	for _, ep := range m.Endpoints {
		add(ep.Method+" "+muxPattern(ep.Path), ep.Path)
	}
	return rs
}

func (rs *routeSet) label(r *http.Request) string {
	if h, _ := rs.mux.Handler(r); h != nil {
		if l, ok := h.(routeLabel); ok && int(l) < len(rs.labels) {
			return rs.labels[l]
		}
	}
	return otherRoute
}

// taken reports whether a manifest route or endpoint serves GET p.
func (rs *routeSet) taken(p string) bool {
	l := rs.label(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: p}, Host: "engine"})
	return l != otherRoute && !strings.HasPrefix(l, "/_vuka/")
}

// durationBuckets are the latency histograms' upper bounds, in seconds:
// Prometheus clients' defaults.
var durationBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

type histogram struct {
	counts [12]atomic.Uint64 // per bucket, the last +Inf
	sumNs  atomic.Int64
}

func (h *histogram) observe(d time.Duration) {
	s := d.Seconds()
	i := sort.SearchFloat64s(durationBuckets, s)
	h.counts[i].Add(1)
	h.sumNs.Add(int64(d))
}

type httpKey struct {
	route, method string
	code          int
}

type httpDurKey struct{ route, method string }

// requestMethods bounds the method label: any other is "other".
var requestMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}

func methodLabel(m string) string {
	if requestMethods[m] {
		return m
	}
	return "other"
}

// observe serves r with h, counting it by route, method and status, and
// its duration unless it is a live socket or event stream: those last as
// long as the page is open.
func (o *observer) observe(h http.Handler, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	h.ServeHTTP(sw, r)
	code := sw.code
	if code == 0 {
		code = http.StatusOK
	}
	if code < 100 || code > 599 {
		code = 0
	}
	route, method := o.routes.label(r), methodLabel(r.Method)
	o.counter(&o.httpSeries, httpKey{route, method, code}).Add(1)
	if code == http.StatusSwitchingProtocols || route == "/_vuka/live" && r.Method == http.MethodGet {
		return
	}
	o.hist(&o.httpSeries, httpDurKey{route, method}).observe(time.Since(start))
}

func (o *observer) counter(m *sync.Map, key any) *atomic.Uint64 {
	if c, ok := m.Load(key); ok {
		return c.(*atomic.Uint64)
	}
	c, _ := m.LoadOrStore(key, new(atomic.Uint64))
	return c.(*atomic.Uint64)
}

func (o *observer) hist(m *sync.Map, key any) *histogram {
	if h, ok := m.Load(key); ok {
		return h.(*histogram)
	}
	h, _ := m.LoadOrStore(key, new(histogram))
	return h.(*histogram)
}

// statusWriter notes a response's status, passing on what the server's
// writer can do: hijacking (the live socket), flushing (the event
// stream), ReadFrom (a static file's sendfile).
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, r)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	if w.code == 0 {
		w.code = http.StatusSwitchingProtocols
	}
	return hj.Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// -- the host's calls ---------------------------------------------------

// hostCaller is what the bridges call the host over: e.base — Run's pool,
// or an Attach's in-process caller — its calls counted and timed when
// metrics are on, and bounded by the call timeout when one is set.
func (e *engine) hostCaller() hostproto.Caller {
	c := e.base
	if e.obs != nil && e.obs.metrics {
		c = obsCaller{c, e.obs}
	}
	if e.callT > 0 {
		// the call timeout, outermost: a timed-out call is observed with
		// its deadline's error (calltimeout.go)
		c = timedCaller{c, e.callT, e.wd, hostproto.CarriesValues(e.base)}
	}
	if e.cfg.Dev {
		c = spanCaller{c} // the toolbar's Timeline: a span for every call (spans.go)
	}
	return c
}

type obsCaller struct {
	hostproto.Caller
	o *observer
}

// Call is the pool's, timed from the bridge's call to the host's reply:
// waiting for a process included.
func (c obsCaller) Call(ctx context.Context, method string, params, result any) error {
	start := time.Now()
	err := c.Caller.Call(ctx, method, params, result)
	c.o.hostCall(method, params, time.Since(start), err)
	return err
}

func (c obsCaller) NotifyAsync(method string, params any) {
	c.o.callSeriesOf(method).n.Add(1)
	c.Caller.NotifyAsync(method, params)
}

type callSeries struct {
	n   atomic.Uint64
	dur histogram
}

func (o *observer) callSeriesOf(method string) *callSeries {
	if s, ok := o.callSeries.Load(method); ok {
		return s.(*callSeries)
	}
	s, _ := o.callSeries.LoadOrStore(method, new(callSeries))
	return s.(*callSeries)
}

func (o *observer) hostCall(method string, params any, d time.Duration, err error) {
	s := o.callSeriesOf(method)
	s.n.Add(1)
	s.dur.observe(d)
	if err != nil {
		o.counter(&o.callErrs, [2]string{method, errorCode(err)}).Add(1)
	}
	if method == "cron" {
		var name string
		switch req := params.(type) {
		case hostproto.CronRequest:
			name = req.Name
		case *hostproto.CronRequest:
			name = req.Name
		}
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		o.counter(&o.cronRuns, [2]string{name, outcome}).Add(1)
	}
}

// errorCodes bounds the code label: a host's err code is the host's to
// name, so any other is "other".
var errorCodes = map[string]bool{
	"internal": true, "invalid": true, "bad_params": true, "bad_request": true, "not_found": true,
	"unauthorized": true, "unauthenticated": true, "forbidden": true, "conflict": true,
	"unknown_method": true, "unknown_component": true, "session_cycle_live": true,
	"handler_failed": true, "bad_result": true, "unavailable": true, "too_large": true, "cron_failed": true, "timeout": true,
}

func errorCode(err error) string {
	var he *host.Error
	switch {
	case errors.As(err, &he):
		if errorCodes[he.Code] {
			return he.Code
		}
		return "other"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, hostproto.ErrClosed):
		return "closed"
	}
	return "other"
}

// cacheResult counts a page cache or shared cache lookup.
func (o *observer) cacheResult(kind int, hit bool) {
	if o == nil || !o.metrics {
		return
	}
	i := 0
	if hit {
		i = 1
	}
	o.cache[kind][i].Add(1)
}

// -- the exposition -----------------------------------------------------

func (o *observer) serveMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !o.metrics {
		http.NotFound(w, r)
		return
	}
	writeUncached(w, "text/plain; version=0.0.4; charset=utf-8", http.StatusOK)
	if r.Method == http.MethodGet {
		o.write(w)
	}
}

// write is the metrics in the Prometheus text format, each family's
// series sorted by their labels.
func (o *observer) write(out io.Writer) {
	w := bufio.NewWriter(out)
	defer w.Flush()
	e := o.e

	family(w, "vuka_http_requests_total", "counter", "HTTP requests served, by route pattern, method and status (health and metrics not counted).")
	var reqs []series
	var durs []hseries
	o.httpSeries.Range(func(k, v any) bool {
		switch k := k.(type) {
		case httpKey:
			code := strconv.Itoa(k.code)
			if k.code == 0 {
				code = "other"
			}
			reqs = append(reqs, series{labels(lbl{"route", k.route}, lbl{"method", k.method}, lbl{"code", code}), float64(v.(*atomic.Uint64).Load())})
		case httpDurKey:
			durs = append(durs, hseries{labels(lbl{"route", k.route}, lbl{"method", k.method}), v.(*histogram)})
		}
		return true
	})
	writeSeries(w, "vuka_http_requests_total", reqs)
	family(w, "vuka_http_request_duration_seconds", "histogram", "HTTP request latency, by route pattern and method; live sockets and event streams excluded.")
	writeHists(w, "vuka_http_request_duration_seconds", durs)

	e.inflight.mu.Lock()
	inflight := len(e.inflight.reqs)
	e.inflight.mu.Unlock()
	gauge(w, "vuka_http_requests_in_flight", "HTTP requests being served now, live event streams included.", float64(inflight))

	family(w, "vuka_host_calls_total", "counter", "Calls the engine made to its host, by method.")
	family(w, "vuka_host_call_duration_seconds", "histogram", "Host call latency from the engine's call to the host's reply, waiting for a process included, by method.")
	var calls []series
	var cdurs []hseries
	o.callSeries.Range(func(k, v any) bool {
		s := v.(*callSeries)
		l := labels(lbl{"method", k.(string)})
		calls = append(calls, series{l, float64(s.n.Load())})
		if s.dur.count() > 0 {
			cdurs = append(cdurs, hseries{l, &s.dur})
		}
		return true
	})
	writeSeries(w, "vuka_host_calls_total", calls)
	writeHists(w, "vuka_host_call_duration_seconds", cdurs)
	family(w, "vuka_host_call_errors_total", "counter", "Host calls answered with an error or not answered, by method and code.")
	writeSeries(w, "vuka_host_call_errors_total", pairs(&o.callErrs, "method", "code"))

	if p := e.procs.pool; p != nil {
		st := p.Stats()
		gauge(w, "vuka_host_processes", "Connections to host processes the engine holds.", float64(len(st.InFlight)))
		gauge(w, "vuka_host_processes_target", "Host processes the host asked to serve from.", float64(st.Target))
		gauge(w, "vuka_host_process_concurrency", "Calls each host process may have in flight (0: no limit).", float64(st.Limit))
		family(w, "vuka_host_process_calls_in_flight", "gauge", "Calls in flight on each host process's connection.")
		var per []series
		for i, n := range st.InFlight {
			per = append(per, series{labels(lbl{"process", strconv.Itoa(i)}), float64(n)})
		}
		writeSeries(w, "vuka_host_process_calls_in_flight", per)
		gauge(w, "vuka_host_calls_waiting", "Calls waiting for a host process: every one at its concurrency, or none connected.", float64(st.Waiting))
		gauge(w, "vuka_host_calls_queued", "Calls waiting behind their session's call in flight.", float64(st.Queued))
	}

	family(w, "vuka_cache_requests_total", "counter", "Cache lookups, by cache (page: the page cache, kv: the shared cache) and result.")
	var cs []series
	for kind, name := range []string{"page", "kv"} {
		for i, res := range []string{"miss", "hit"} {
			cs = append(cs, series{labels(lbl{"cache", name}, lbl{"result", res}), float64(o.cache[kind][i].Load())})
		}
	}
	writeSeries(w, "vuka_cache_requests_total", cs)
	family(w, "vuka_cache_entries", "gauge", "Entries the caches hold.")
	var entries []series
	if e.cache != nil {
		entries = append(entries, series{labels(lbl{"cache", "page"}), float64(e.cache.len())})
	}
	if e.kv != nil {
		entries = append(entries, series{labels(lbl{"cache", "kv"}), float64(e.kv.len())})
	}
	writeSeries(w, "vuka_cache_entries", entries)

	if app := e.app.Load(); app != nil {
		live := stophook.Open(app)
		family(w, "vuka_live_connections", "gauge", "Live pages' connections, by transport.")
		writeSeries(w, "vuka_live_connections", []series{
			{labels(lbl{"transport", "websocket"}), float64(live.Sockets)},
			{labels(lbl{"transport", "sse"}), float64(live.Streams)},
		})
		gauge(w, "vuka_live_joined", "Live connections joined to their page.", float64(live.Joined))
		gauge(w, "vuka_live_parked", "Pages rendered and waiting for their live join.", float64(live.Parked))
		b := obshook.Broadcast(app)
		family(w, "vuka_broadcasts_total", "counter", "Broadcast messages delivered to this engine's pages.")
		writeSeries(w, "vuka_broadcasts_total", []series{{"", float64(b.Published)}})
		family(w, "vuka_broadcast_deliveries_total", "counter", "Live connections broadcast messages were handed to: their fan-out, summed.")
		writeSeries(w, "vuka_broadcast_deliveries_total", []series{{"", float64(b.Delivered)}})
	}

	family(w, "vuka_cron_runs_total", "counter", "Cron runs, by cron and outcome.")
	writeSeries(w, "vuka_cron_runs_total", pairs(&o.cronRuns, "cron", "outcome"))
}

func (h *histogram) count() uint64 {
	var n uint64
	for i := range h.counts {
		n += h.counts[i].Load()
	}
	return n
}

type lbl struct{ k, v string }

type series struct {
	labels string
	v      float64
}

type hseries struct {
	labels string
	h      *histogram
}

// labels is {k="v",…}, its values escaped as the format has them.
func labels(ls ...lbl) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, l := range ls {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(l.k)
		b.WriteString(`="`)
		b.WriteString(labelEscaper.Replace(l.v))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func pairs(m *sync.Map, k1, k2 string) []series {
	var out []series
	m.Range(func(k, v any) bool {
		kk := k.([2]string)
		out = append(out, series{labels(lbl{k1, kk[0]}, lbl{k2, kk[1]}), float64(v.(*atomic.Uint64).Load())})
		return true
	})
	return out
}

func family(w io.Writer, name, typ, help string) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func gauge(w io.Writer, name, help string, v float64) {
	family(w, name, "gauge", help)
	fmt.Fprintf(w, "%s %s\n", name, num(v))
}

func writeSeries(w io.Writer, name string, ss []series) {
	sort.Slice(ss, func(i, j int) bool { return ss[i].labels < ss[j].labels })
	for _, s := range ss {
		fmt.Fprintf(w, "%s%s %s\n", name, s.labels, num(s.v))
	}
}

func writeHists(w io.Writer, name string, hs []hseries) {
	sort.Slice(hs, func(i, j int) bool { return hs[i].labels < hs[j].labels })
	for _, s := range hs {
		inner := strings.TrimSuffix(strings.TrimPrefix(s.labels, "{"), "}")
		if inner != "" {
			inner += ","
		}
		var cum uint64
		for i := range s.h.counts {
			cum += s.h.counts[i].Load()
			le := "+Inf"
			if i < len(durationBuckets) {
				le = num(durationBuckets[i])
			}
			fmt.Fprintf(w, "%s_bucket{%sle=\"%s\"} %d\n", name, inner, le, cum)
		}
		fmt.Fprintf(w, "%s_sum%s %s\n", name, s.labels, num(time.Duration(s.h.sumNs.Load()).Seconds()))
		fmt.Fprintf(w, "%s_count%s %d\n", name, s.labels, cum)
	}
}

func num(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
