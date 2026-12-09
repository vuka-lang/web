// Package hostengine is the host engine's serving side (vuka-lang/vuka
// docs/design/host-engine.md): it connects to a host process over host
// protocol v0 (internal/hostproto), takes the host's component manifest,
// serves the manifest's routes as live pages of a web app — the same
// page path a Go page takes: first render over HTTP, the live socket's
// joins, events and broadcasts — and runs until the host stops it or
// goes away. cmd/vuka-engine is its command.
package hostengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/csshook"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/islandhook"
	"github.com/vuka-lang/web/v2/internal/joinhook"
	"github.com/vuka-lang/web/v2/internal/stophook"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Config is what the engine runs with: cmd/vuka-engine's flags.
type Config struct {
	HostSock string // the host's unix socket (--host-sock)
	// HostTCP is the host's loopback TCP address (--host-tcp), for a
	// platform whose host can't listen on a unix socket (Windows):
	// one of HostSock and HostTCP, never both. On TCP the engine
	// authenticates every connection it dials with HostToken before
	// anything else travels (see hello).
	HostTCP string
	// HostToken is the run's shared secret ($VUKA_HOST_TOKEN), required
	// with HostTCP: the host minted it and verifies it before sending
	// ready, standing in for the socket file's permissions.
	HostToken string
	Manifest  string // the manifest's file (--manifest); "" takes ready's
	Addr      string // where to serve (--addr); "" is ":" + $PORT, else ":8080"
	Dev       bool   // development (--dev): err frames logged, errors in responses
	// SecureCookie sets the visitor's session cookie's Secure flag on
	// every response, not only on HTTPS requests (--secure-cookie): for
	// TLS ending at a proxy that doesn't say so, as auth.Config has it.
	SecureCookie bool

	// TrustedProxies, Compression ("1"–"11" or "off"), MaxBody (bytes;
	// negative: none), NoSecurityHeaders and Headers are the app's [server]
	// trusted_proxies, compression, max_body and headers
	// (serversettings.go) when set here — the flags — else its
	// configuration's.
	TrustedProxies    []string
	Compression       string
	MaxBody           int64
	NoSecurityHeaders bool
	Headers           *web.SecurityHeaders

	// Health and Metrics are the app's [server] health and metrics
	// (observe.go) when set here — the flags — else its configuration's:
	// a path, an address of their own for metrics, or "off".
	Health, Metrics string

	// RateLimit is the app's [server.ratelimit] when set here — the
	// --ratelimit flag, "rate[+burst][/window]" or "off" — else its
	// configuration's (ratelimit.go).
	RateLimit string

	// Relay, LiveKey and Replicas are the app's [server] relay, live_key
	// and replicas (replicas.go) when set here; else its configuration's.
	Relay    string
	LiveKey  string
	Replicas int
	// Store is the app's [server] store (storeconfig.go) when set here
	// (--store); else its configuration's: memory, redis or db.
	Store string
	// DB is a database the program already holds, the db store's table in
	// place of the app's [db] url (the embedded engine: the host
	// program's own handle and driver); DBDialect is its dialect: sqlite,
	// postgres (pgsql) or mysql (mariadb). The engine never closes it.
	DB        *sql.DB
	DBDialect string
	// Sessions is the program's own session in place of the engine's
	// visitor cookie (sessions_ext.go); nil keeps the cookie.
	Sessions Sessions
	// HTTPEvents has the live pages' events go as POSTs on the page's own URL
	// (web.LiveEvents), through the program's routing and middleware; the
	// pushes still come down an event stream.
	HTTPEvents bool
	// HibernateAfter puts a live page that sends and receives nothing for
	// this long to sleep (web.LiveHibernateAfter): its components' JSON state
	// is kept, the session let go, and the host asked nothing until the page
	// wakes. 0 keeps every page awake.
	HibernateAfter time.Duration
	// CallTimeout is the app's [server] call_timeout (calltimeout.go)
	// when set here — the flag: a duration, or "off" — else its
	// configuration's: how long one host call may run before it fails
	// and the engine probes its process (60s unset; 0/off for none).
	CallTimeout string

	Log *log.Logger // nil: stderr

	// DialTimeout is how long the host's socket may take to accept the
	// engine's connection (10s when 0); ReadyTimeout how long the host
	// may take to send ready once connected (30s when 0); ShutdownTimeout
	// how long a stop or the host going away waits for requests in flight
	// and live pages to end (10s when 0).
	DialTimeout, ReadyTimeout, ShutdownTimeout time.Duration
}

// ready's params and result. caps are the protocol's optional parts the
// host takes (hostproto.Caps); the reply lists those of them the engine
// uses, so a host can tell an engine that predates them (no caps in the
// reply) from one that doesn't.
type readyParams struct {
	Manifest json.RawMessage `json:"manifest"`
	Caps     []string        `json:"caps"`
}

type readyResult struct {
	Addr string   `json:"addr"`
	Caps []string `json:"caps"`
	// Config is the app's configuration, resolved (config.go): with the
	// config cap.
	Config map[string]any `json:"config,omitempty"`
}

// publish's params.
type publishParams struct {
	Topic *string `json:"topic"`
	// Shared names a shared component of the manifest to deliver Data to,
	// in place of a topic (host.Component.Shared).
	Shared *string `json:"shared"`
	Data   any     `json:"data"`
}

type readyCall struct {
	params json.RawMessage
	caps   hostproto.Caps
	answer chan readyAnswer
}

type readyAnswer struct {
	addr   string
	caps   hostproto.Caps
	config map[string]any
	err    error
}

// engine is one run's state, shared by the run and its host's requests.
type engine struct {
	cfg  Config
	logf func(format string, args ...any)

	// base is what the bridges call the host over before observability
	// wraps it (observe.go hostCaller): Run's pool over the socket, or an
	// Attach's in-process caller.
	base hostproto.Caller

	ready    chan readyCall
	stop     chan chan struct{}
	readied  atomic.Bool
	app      atomic.Pointer[web.App]
	name     string                       // the manifest's, once ready
	mounted  *tracker                     // the instances mounted in the host, once ready
	config   map[string]any               // the app's configuration, resolved at ready (config.go)
	uploads  atomic.Pointer[host.Uploads] // the app's upload fields' files, once ready
	cache    *pageCache                   // the app's page cache (pagecache.go); nil: none
	reads    *reads                       // the app's database and its reads (reads.go); nil: none
	kv       *kvCache                     // the app's shared cache (kvcache.go)
	caps     hostproto.Caps               // what the host declared, once ready
	inflight inflight                     // the HTTP requests being served
	ident    atomic.Pointer[identity]     // the visitors' sign-ins (identity.go), with the identity cap
	conns    conns                        // the HTTP connections, by state
	rep      *replicas                    // the other engines serving the app (replicas.go); nil: none
	store    store.Store                  // sessions, tokens, throttle, cron claims (storeconfig.go); nil before ready

	// the manifest, once ready: its crons, which run_cron runs (crons.go)
	manifest atomic.Pointer[host.Manifest]

	jobs *jobRunner // the manifest's jobs over the store (jobs.go); nil: none

	procs processes // the host's connections beyond the first (processes.go)

	streams atomic.Pointer[streams] // the requests a host streams to or reads (streams.go), once ready

	obs *observer // health and metrics (observe.go); nil: neither

	callT time.Duration // the call timeout (calltimeout.go), once ready; 0: none
	wd    *watchdog     // the stuck-process watchdog; nil with no call timeout
}

// Run connects to the host, serves its app once it sent ready, and
// returns once the host sent stop, closed the socket, or ctx ended —
// after a graceful shutdown, nil. An error is the engine failing to
// start: the socket, the manifest, the address.
func Run(ctx context.Context, cfg Config) error {
	lg := cfg.Log
	if lg == nil {
		lg = log.New(os.Stderr, "vuka-engine: ", log.LstdFlags)
	}
	e := &engine{cfg: cfg, logf: lg.Printf, ready: make(chan readyCall), stop: make(chan chan struct{}, 1), kv: newKVCache()}
	defer e.procs.stopping()
	if cfg.HostSock == "" && cfg.HostTCP == "" {
		return errors.New("no host transport: --host-sock names the unix socket the host listens on, --host-tcp its loopback TCP address")
	}
	if cfg.HostSock != "" && cfg.HostTCP != "" {
		return errors.New("--host-sock and --host-tcp: one or the other, not both")
	}
	if cfg.HostTCP != "" && cfg.HostToken == "" {
		return errors.New("--host-tcp needs the host's token in $VUKA_HOST_TOKEN")
	}
	var file []byte
	if cfg.Manifest != "" {
		var err error
		if file, err = os.ReadFile(cfg.Manifest); err != nil {
			return fmt.Errorf("the manifest: %w", err)
		}
		e.procs.file = file
	}
	sock, err := connect(ctx, cfg, or(cfg.DialTimeout, 10*time.Second))
	if err != nil {
		return err
	}
	conn := hostproto.New(sock, e.handle)
	defer conn.Close()

	// ready: the host's first request
	var rc readyCall
	timer := time.NewTimer(or(cfg.ReadyTimeout, 30*time.Second))
	defer timer.Stop()
	select {
	case rc = <-e.ready:
	case <-conn.Done():
		return fmt.Errorf("the host closed the socket before ready: %v", conn.Err())
	case <-timer.C:
		return errors.New("the host sent no ready")
	case <-ctx.Done():
		return ctx.Err()
	}
	e.base = e.caller(conn)
	srv, ln, err := e.start(ctx, file, rc.params, rc.caps)
	if err != nil {
		rc.answer <- readyAnswer{err: err}
		dctx, done := context.WithTimeout(context.Background(), time.Second)
		conn.Drain(dctx) // the reply reaches the host before the socket closes
		done()
		return err
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	rc.answer <- readyAnswer{addr: ln.Addr().String(), caps: rc.caps, config: e.config}
	e.logf("serving %s on %s", e.name, ln.Addr())

	var stopped chan struct{}
	var serveErr error
	select {
	case stopped = <-e.stop:
		e.logf("the host sent stop")
	case <-conn.Done():
		e.logf("the host closed the socket")
	case serveErr = <-served:
	case <-ctx.Done():
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, e.shutdown(srv, conn, stopped))
}

// replyTimeout bounds stop's reply and the unmounts before it reaching the
// host once the shutdown is done, or its deadline passed.
const replyTimeout = time.Second

// shutdown ends the serving: the server's Shutdown, closing the live pages
// as it starts (a page on the event-stream fallback is a request in flight,
// which Shutdown would otherwise wait for), the app's Stop, and — for a
// stop (stopped non-nil) — the unmounts of the pages it closed reaching the
// host, then stop's reply. The shutdown has ShutdownTimeout; when that
// passes, what was still draining is logged on one line and closed at once,
// and the stop goes on to its reply: a deadline is a degraded stop, not a
// failed one, so it isn't an error.
func (e *engine) shutdown(srv *http.Server, conn *hostproto.Conn, stopped chan struct{}) error {
	app := e.app.Load()
	timeout := or(e.cfg.ShutdownTimeout, 10*time.Second)
	sctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	e.procs.stopping() // no more host connections dialed (processes.go)
	e.obs.close()      // readiness answers down (observe.go)
	e.jobs.quiesce()   // no more jobs claimed; running ones' progress answers stop (jobs.go)
	srv.RegisterOnShutdown(func() { stophook.Close(app) })
	if sts := e.streams.Load(); sts != nil {
		srv.RegisterOnShutdown(sts.shutdown) // the event streams end (streams.go)
	}
	// A connection that hasn't sent a request yet (a browser's preconnect)
	// carries no work, yet Shutdown counts it as busy for its first 5s.
	srv.RegisterOnShutdown(e.conns.closeUnused)
	forced := make(chan struct{})
	deadline := time.AfterFunc(timeout, func() {
		defer close(forced)
		e.logf("%s", e.draining(timeout, conn, stopped != nil))
		srv.Close() // the requests in flight and the connections they hold
		// and the live sockets: a close handshake a page doesn't answer
		// holds its socket's Close (and so the app's) for seconds, which
		// only the connection under it closing cuts short
		e.conns.closeIn(http.StateHijacked)
		stophook.Force(app)
	})
	err := errors.Join(srv.Shutdown(sctx), app.Stop(sctx))
	e.jobs.stop(sctx) // the runs in flight end, or go back to pending unspent
	e.reads.close()   // the pages are done with the database
	e.rep.close()     // the other engines drop this one's presence
	e.closeStore()
	if stopped != nil {
		// the pages closing unmount their instances: those reach the host
		// before stop's reply
		e.mounted.wait(sctx)
	}
	rctx, done := context.WithTimeout(context.Background(), replyTimeout)
	defer done()
	if !deadline.Stop() {
		<-forced // the line is logged and what it named is closed
		err = dropDeadline(err)
		if stopped != nil {
			e.mounted.wait(rctx) // the pages it closed unmounting
		}
	}
	if stopped != nil {
		e.procs.flush(rctx) // unmounts sent over the later connections
		close(stopped)      // stop's reply goes out…
		if conn != nil {
			conn.Drain(rctx) // …before the socket closes
		}
	}
	e.procs.finish(rctx) // and the later connections' (processes.go)
	return err
}

// dropDeadline is err without the shutdown's context ending: the deadline
// passing was logged with what it cut short.
func dropDeadline(err error) error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var keep []error
		for _, e := range j.Unwrap() {
			keep = append(keep, dropDeadline(e))
		}
		return errors.Join(keep...)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// draining is the line a shutdown's deadline logs: what was still open
// then. The HTTP side is the server's connections in flight (the requests
// they serve, with how long each has run: a long one is a stream or a
// handler not returning); the live side the app's live connections, parked
// sessions and development sockets; the host side the instances mounted in
// the host and not unmounted yet, and the frames to or from it not written
// yet (stop's own reply aside).
func (e *engine) draining(timeout time.Duration, conn *hostproto.Conn, stopping bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "stop: the shutdown deadline (%s) passed, closing what was still draining:", timeout)
	reqs := e.inflight.list()
	fmt.Fprintf(&b, " http_requests=%d", len(reqs))
	if len(reqs) > 0 {
		fmt.Fprintf(&b, " [%s]", strings.Join(reqs, ", "))
	}
	n := e.conns.count()
	fmt.Fprintf(&b, " http_conns=%d (new=%d active=%d idle=%d hijacked=%d)",
		n[http.StateNew]+n[http.StateActive]+n[http.StateIdle]+n[http.StateHijacked],
		n[http.StateNew], n[http.StateActive], n[http.StateIdle], n[http.StateHijacked])
	if app := e.app.Load(); app != nil {
		l := stophook.Open(app)
		fmt.Fprintf(&b, " live_sockets=%d live_streams=%d live_joined=%d parked=%d parked_parts=%d dev_sockets=%d",
			l.Sockets, l.Streams, l.Joined, l.Parked, l.Parts, l.Dev)
	}
	if e.mounted != nil {
		comps := e.mounted.components()
		fmt.Fprintf(&b, " unmounts_pending=%d", len(comps))
		if len(comps) > 0 {
			fmt.Fprintf(&b, " [%s]", strings.Join(comps, ", "))
		}
	}
	pending := e.procs.pending()
	if conn != nil {
		pending += conn.Pending()
	}
	if stopping && pending > 0 {
		pending-- // stop's own reply, which goes out next
	}
	fmt.Fprintf(&b, " host_frames_pending=%d", pending)
	return b.String()
}

// conns is the server's connections, each in its state
// (http.Server.ConnState) — a hijacked one, a live page's socket, kept
// until it is closed — from the listener's accept (connListener) to the
// close of the connection, whoever closes it.
type conns struct {
	mu sync.Mutex
	m  map[net.Conn]http.ConnState
}

// connListener is a listener whose connections conns tracks.
type connListener struct {
	net.Listener
	cs *conns
}

func (l connListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	tc := &trackedConn{Conn: c, cs: l.cs}
	l.cs.set(tc, http.StateNew)
	return tc, nil
}

type trackedConn struct {
	net.Conn
	cs *conns
}

func (c *trackedConn) Close() error {
	c.cs.remove(c)
	return c.Conn.Close()
}

// ReadFrom and CloseWrite keep what the server finds on a TCP connection:
// sendfile for a file's response, the half-close before closing one.
func (c *trackedConn) ReadFrom(r io.Reader) (int64, error) { return io.Copy(c.Conn, r) }

func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (cs *conns) set(c net.Conn, st http.ConnState) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.m == nil {
		cs.m = map[net.Conn]http.ConnState{}
	}
	cs.m[c] = st
}

func (cs *conns) remove(c net.Conn) {
	cs.mu.Lock()
	delete(cs.m, c)
	cs.mu.Unlock()
}

// track is the server's ConnState.
func (cs *conns) track(c net.Conn, st http.ConnState) {
	if st == http.StateClosed {
		cs.remove(c)
		return
	}
	if _, ok := c.(*trackedConn); ok {
		cs.set(c, st)
	}
}

// closeIn closes the connections in one of the states.
func (cs *conns) closeIn(states ...http.ConnState) {
	cs.mu.Lock()
	var close []net.Conn
	for c, st := range cs.m {
		if slices.Contains(states, st) {
			close = append(close, c)
		}
	}
	cs.mu.Unlock()
	for _, c := range close {
		c.Close()
	}
}

// closeUnused closes the connections no request arrived on yet, as
// Shutdown itself does once they are 5s old. A request whose first bytes
// were arriving just then is cut, as it would be refused on a new
// connection: the listener is closed.
func (cs *conns) closeUnused() { cs.closeIn(http.StateNew) }

// count is how many connections are in each state.
func (cs *conns) count() map[http.ConnState]int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	n := map[http.ConnState]int{}
	for _, st := range cs.m {
		n[st]++
	}
	return n
}

// inflight is the server's requests in flight, for the deadline's line.
type inflight struct {
	mu   sync.Mutex
	next uint64
	reqs map[uint64]inflightReq
}

type inflightReq struct {
	method, path string
	stream       bool
	start        time.Time
}

func (f *inflight) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.next++
		id := f.next
		if f.reqs == nil {
			f.reqs = map[uint64]inflightReq{}
		}
		f.reqs[id] = inflightReq{method: r.Method, path: r.URL.Path, stream: r.URL.Query().Get("transport") == "sse", start: time.Now()}
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			delete(f.reqs, id)
			f.mu.Unlock()
		}()
		h.ServeHTTP(w, r)
	})
}

// list names the requests in flight, oldest first: method, path (no
// query: it may carry a token), an event stream marked, and how long each
// has run.
func (f *inflight) list() []string {
	f.mu.Lock()
	reqs := make([]inflightReq, 0, len(f.reqs))
	for _, r := range f.reqs {
		reqs = append(reqs, r)
	}
	f.mu.Unlock()
	slices.SortFunc(reqs, func(a, b inflightReq) int { return a.start.Compare(b.start) })
	out := make([]string, len(reqs))
	for i, r := range reqs {
		kind := ""
		if r.stream {
			kind = " live event stream"
		}
		out[i] = fmt.Sprintf("%s %s%s %s", r.method, r.path, kind, time.Since(r.start).Round(time.Millisecond))
	}
	return out
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// connect dials the host — its unix socket, or its loopback TCP address —
// trying again while it isn't there yet (the host may still be setting it
// up) until timeout. A TCP connection is authenticated with hello before
// it is returned; a unix one travels as it always has.
func connect(ctx context.Context, cfg Config, timeout time.Duration) (net.Conn, error) {
	network, addr := "unix", cfg.HostSock
	if cfg.HostTCP != "" {
		network, addr = "tcp", cfg.HostTCP
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	for {
		c, err := d.DialContext(ctx, network, addr)
		if err == nil {
			if network != "tcp" {
				return c, nil
			}
			if err := hello(c, cfg.HostToken, timeout); err != nil {
				c.Close()
				return nil, err
			}
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connecting to the host at %s: %w", addr, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// hello authenticates a TCP connection to the host: the engine's first
// frame is the request hello carrying the run's token, and nothing else
// is sent until the host's empty reply — the host verifies the token
// before it reveals anything (ready, the manifest). Its id is 0; the
// connection's own ids start at 1, so the handshake can't collide with a
// request sent after it.
func hello(c net.Conn, token string, timeout time.Duration) error {
	params, err := json.Marshal(map[string]string{"token": token})
	if err != nil {
		return err
	}
	c.SetDeadline(time.Now().Add(timeout))
	defer c.SetDeadline(time.Time{})
	if err := hostproto.WriteFrame(c, hostproto.Frame{ID: 0, Method: "hello", Params: params}); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	f, err := hostproto.ReadFrame(c)
	if err != nil {
		return fmt.Errorf("hello: no reply from the host (a token it didn't take?): %w", err)
	}
	if f.Err != nil {
		return fmt.Errorf("hello: the host refused the engine: %s", f.Err.Message)
	}
	if f.IsRequest() || f.ID != 0 {
		return errors.New("hello: the host answered with something else")
	}
	return nil
}

// handle answers the host's requests: ready, publish, the cache's calls, stop.
func (e *engine) handle(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "ready":
		if !e.readied.CompareAndSwap(false, true) {
			return nil, &host.Error{Code: "already_ready", Message: "ready was sent already"}
		}
		var p readyParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		rc := readyCall{params: p.Manifest, caps: hostproto.ParseCaps(p.Caps), answer: make(chan readyAnswer, 1)}
		select {
		case e.ready <- rc:
		case <-ctx.Done():
			return nil, hostproto.ErrClosed
		}
		a := <-rc.answer
		if a.err != nil {
			return nil, &host.Error{Code: "ready_failed", Message: a.err.Error()}
		}
		res := readyResult{Addr: a.addr, Caps: a.caps.List()}
		if a.caps.Config {
			res.Config = a.config
			if res.Config == nil {
				res.Config = map[string]any{}
			}
		}
		e.procs.readied(res, p.Manifest) // processes.go
		return res, nil
	case "publish":
		app := e.app.Load()
		if app == nil {
			return nil, &host.Error{Code: "not_ready", Message: "publish before ready was answered"}
		}
		var p publishParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if p.Shared != nil {
			if p.Topic != nil {
				return nil, &host.Error{Code: "bad_params", Message: "publish: a topic or a shared component, not both"}
			}
			if !e.sharedComponent(*p.Shared) {
				return nil, &host.Error{Code: "unknown_component", Message: "publish: " + *p.Shared + " is no shared component of the manifest"}
			}
			if err := app.BroadcastSharedKey(ctx, host.SharedPrefix+*p.Shared, p.Data); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if p.Topic == nil {
			return nil, &host.Error{Code: "bad_params", Message: "publish: no topic"}
		}
		e.purgeTopic(*p.Topic) // the caches' entries tagged with the topic are stale now (kvcache.go)
		if err := app.Broadcast(ctx, *p.Topic, p.Data); err != nil {
			return nil, err
		}
		return nil, nil
	case "cache_purge":
		if e.app.Load() == nil {
			return nil, &host.Error{Code: "not_ready", Message: "cache_purge before ready was answered"}
		}
		res, err := e.purgeAll(params) // kvcache.go
		if err == nil {
			e.rep.purged(purgeTags(params)) // and every other engine's (replicas.go)
		}
		return res, err
	case "cache_get", "cache_set", "cache_delete", "cache_release":
		res, err := e.kvCall(ctx, method, params) // kvcache.go
		if err == nil && method == "cache_delete" {
			e.rep.forgot(deletedKey(params)) // and every other engine's (replicas.go)
		}
		return res, err
	case "config":
		if e.app.Load() == nil {
			return nil, &host.Error{Code: "not_ready", Message: "config before ready was answered"}
		}
		return configCall(ctx, params)
	case "read_upload":
		ups := e.uploads.Load()
		if ups == nil {
			return nil, &host.Error{Code: "not_ready", Message: "read_upload before ready was answered"}
		}
		var p host.ReadUploadRequest
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		return ups.Read(p)
	case "job_enqueue", "job_get", "job_cancel", "job_list", "job_progress":
		return e.jobsCall(ctx, method, params) // jobs.go
	case "run_cron": // crons.go
		app, m := e.app.Load(), e.manifest.Load()
		if app == nil || m == nil {
			return nil, &host.Error{Code: "not_ready", Message: "run_cron before ready was answered"}
		}
		var p runCronParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		return runCron(ctx, app, m, p)
	case "processes": // processes.go
		return e.processesCall(params)
	case "body_chunk", "read_body": // streams.go
		return e.streams.Load().call(ctx, method, params)
	case "refresh_user", "login_wait":
		return e.identityCall(method, params) // identity.go
	case "issue_token", "revoke_token", "revoke_user":
		return e.tokenCall(method, params) // tokens.go
	case "stop":
		if e.app.Load() == nil {
			return nil, &host.Error{Code: "not_ready", Message: "stop before ready was answered"}
		}
		done := make(chan struct{})
		select {
		case e.stop <- done:
		default:
			return nil, &host.Error{Code: "stopping", Message: "stop was sent already"}
		}
		select {
		case <-done:
		case <-ctx.Done():
		}
		return nil, nil
	}
	return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
}

func decodeParams(params json.RawMessage, v any) error {
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(params, v); err != nil {
		return &host.Error{Code: "bad_params", Message: err.Error()}
	}
	return nil
}

// start builds the host's app from its manifest (build) and listens on
// the address: what ready answers.
func (e *engine) start(ctx context.Context, file, fromReady json.RawMessage, caps hostproto.Caps) (*http.Server, net.Listener, error) {
	h, m, err := e.build(ctx, file, fromReady, caps)
	if err != nil {
		return nil, nil, err
	}
	addr := e.cfg.Addr
	if addr == "" && hosted(m, caps) {
		if addr, err = configAddr(); err != nil {
			e.stopBuilt()
			return nil, nil, err
		}
	}
	if addr == "" {
		addr = ":8080"
		if p := os.Getenv("PORT"); p != "" {
			addr = ":" + p
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		e.stopBuilt()
		return nil, nil, err
	}
	if err = e.obs.listen(); err != nil {
		ln.Close()
		e.stopBuilt()
		return nil, nil, err
	}
	ln = connListener{ln, &e.conns}
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ConnState: e.conns.track}, ln, nil
}

// stopBuilt undoes build when what follows it fails.
func (e *engine) stopBuilt() {
	if app := e.app.Load(); app != nil {
		app.Stop(context.Background())
	}
	e.rep.close()
	e.reads.close()
	e.closeStore()
}

// build is the host's app from its manifest, started and wrapped as the
// engine serves it, short of listening. The host's components are bridged
// to it with the caps it declared: an UpdateBridge only for a host taking
// update, so that without it a patch mounts afresh. The host is called
// over e.base (hostCaller).
func (e *engine) build(ctx context.Context, file, fromReady json.RawMessage, caps hostproto.Caps) (h http.Handler, mf *host.Manifest, err error) {
	defer func() {
		if err != nil {
			e.reads.close()
			e.closeStore()
		}
	}()
	m, err := manifest(file, fromReady)
	if err != nil {
		return nil, nil, err
	}
	if r, ok := guardedRoute(m); ok && !caps.Guards {
		return nil, nil, fmt.Errorf("the manifest's route %s names guards, and the host didn't declare the %q cap: a host answering the guard call lists it in ready's caps", r, hostproto.CapGuards)
	}
	if err := checkDeferredCap(m, caps); err != nil {
		return nil, nil, err
	}
	if err := checkFormsCap(m, caps); err != nil { // forms.go
		return nil, nil, err
	}
	if err := checkCrons(m, caps); err != nil { // crons.go
		return nil, nil, err
	}
	if err := checkJobs(m, caps); err != nil { // jobs.go
		return nil, nil, err
	}
	if c, ok := onChangeComponent(m); ok && !caps.Bind { // bind.go
		return nil, nil, fmt.Errorf("the manifest's component %s declares on_change, and the host didn't declare the %q cap: a host answering the change call lists it in ready's caps", c, hostproto.CapBind)
	}
	if !caps.Context {
		if err := declaresContext(m); err != nil {
			return nil, nil, err
		}
	}
	if len(m.Raw) > 0 && (!caps.Raw || !caps.Stream) { // raw.go
		return nil, nil, fmt.Errorf("the manifest declares raw prefixes (%s…), and the host didn't declare the %q and %q caps: a host answering request_raw, reading bodies with read_body, lists both in ready's caps", m.Raw[0].Prefix, hostproto.CapRaw, hostproto.CapStream)
	}
	if c, ok := sharedComponent(m); ok && !caps.Shared {
		return nil, nil, fmt.Errorf("the manifest's component %s is shared, and the host didn't declare the %q cap: a host taking one instance's info calls from broadcasts to the component lists it in ready's caps", c, hostproto.CapShared)
	}
	if f, ok := uploadField(m); ok && !caps.Uploads {
		return nil, nil, fmt.Errorf("the manifest's %s is an upload field, and the host didn't declare the %q cap: a host reading its files with read_upload lists it in ready's caps", f, hostproto.CapUploads)
	}
	if hosted(m, caps) {
		// the app's configuration first, as a Go app's Build boots it
		// before serving; --config-dump prints it and exits here
		if e.config, err = resolveConfig(m); err != nil {
			return nil, nil, err
		}
	}
	// the production settings, a Go app's options (serversettings.go)
	srvOpts, err := serverOptions(e.cfg, hosted(m, caps))
	if err != nil {
		return nil, nil, err
	}
	// health and metrics (observe.go)
	if e.obs, err = newObserver(e, m, hosted(m, caps)); err != nil {
		return nil, nil, err
	}
	// several engines serving the app (replicas.go)
	rs, err := replicaConfig(e.cfg, hosted(m, caps))
	if err != nil {
		return nil, nil, err
	}
	// the reads run between the tracker and the host (reads.go)
	if e.reads, err = openReads(ctx, m, e.config); err != nil {
		return nil, nil, err
	}
	// the store under sessions, tokens, the throttle and cron claims (storeconfig.go)
	if e.store, err = e.openStore(ctx, m, caps, rs); err != nil {
		return nil, nil, err
	}
	// the call timeout and the stuck-process watchdog (calltimeout.go)
	if e.callT, err = callTimeout(e.cfg, hosted(m, caps)); err != nil {
		return nil, nil, err
	}
	if e.callT > 0 {
		e.wd = &watchdog{replaceable: e.procs.replaceable, logf: e.logf}
	}
	// the app's rate limits on it (ratelimit.go)
	appLimit, err := limitSetting(e.cfg, hosted(m, caps))
	if err != nil {
		return nil, nil, err
	}
	lim := newLimits(e.store, appLimit, e.logf)
	hp := hostproto.Bridge{C: e.hostCaller(), Caps: caps}
	var hb host.HostBridge = hp
	if e.reads != nil {
		hb = &readsBridge{Bridge: hp, rd: e.reads}
	}
	e.mounted = &tracker{HostBridge: hb, live: map[string]string{}}
	var bridge host.HostBridge = e.mounted
	e.caps = caps
	if bridge, e.cache = e.pageCache(m, e.mounted); e.cache == nil { // pagecache.go
		bridge = e.mounted
	}
	var opts []web.Option
	// the app's routes, for its events' gates (identity.go)
	var gates *host.App
	if caps.Session { // visitor.go
		v := &visitors{store: newVisitsOn(e.store), secure: e.cfg.SecureCookie, asset: assetRequests(m), ext: e.cfg.Sessions}
		if caps.Identity { // identity.go
			if v.ident, err = newIdentity(m.Identity, hostproto.Bridge{C: e.hostCaller(), Caps: caps}); err != nil {
				return nil, nil, err
			}
			v.ident.useStore(e.store, v.store.users)
			v.routeGate = func(p string) *host.Gate { return gates.RouteGate(p) }
			if err = v.withTokens(m, e.config); err != nil { // tokens.go
				return nil, nil, err
			}
			e.ident.Store(v.ident)
		}
		bridge, opts = visitorBridge{bridge, v}, v.options()
	}
	if err := checkIdentityCap(m, caps); err != nil {
		return nil, nil, err
	}
	if rs.liveKey != nil {
		opts = append(opts, web.LiveKey(rs.liveKey))
	}
	if rs.relay != "" {
		if e.rep, err = newReplicas(ctx, rs, m.Name, e.logf); err != nil {
			return nil, nil, err
		}
		opts = append(opts, e.rep.options()...)
	}
	opts = append(opts, storeOptions(e.store, e.rep)...)
	if e.cfg.Dev {
		bridge = logged{bridge, e.logf}
		opts = append(opts, web.WithToolbar())
	}
	if !caps.Update {
		bridge = v0{bridge}
	}
	e.name = m.Name
	opts = append(opts, srvOpts...)
	if e.cfg.HTTPEvents {
		opts = append(opts, web.LiveEvents())
	}
	if e.cfg.HibernateAfter > 0 {
		opts = append(opts, web.LiveHibernateAfter(e.cfg.HibernateAfter))
	}
	sts := newStreams(caps.Stream, rawMaxBody(e.cfg, hosted(m, caps)), e.logf) // streams.go
	e.streams.Store(sts)
	opts = append(opts, streamsOption(sts))
	app, ha, err := newApp(m, bridge, lim, opts...)
	if err != nil {
		e.rep.close()
		return nil, nil, err
	}
	for key, mk := range ha.SharedMakers() {
		app.RegisterShared(key, mk)
	}
	gates = ha
	e.uploads.Store(ha.Uploads())
	if e.cache != nil {
		e.cache.bind(ha)
		e.cache.obs = e.obs
	}
	if e.rep != nil {
		e.rep.bind(ha.Presence(), e.purgeTopic, func(tags []string) { e.cache.purge(tags...); e.kv.purge(tags...) }, func(key string) { e.kv.delete(key) })
		if err := e.rep.start(or(e.cfg.DialTimeout, 10*time.Second)); err != nil {
			return nil, nil, err
		}
	}
	if err := app.Start(ctx); err != nil {
		e.rep.close()
		return nil, nil, err
	}
	e.jobs = newJobRunner(e.store, hostproto.Bridge{C: e.hostCaller(), Caps: caps}, m, e.logf)
	e.jobs.start()
	e.manifest.Store(m)
	e.app.Store(app)
	return e.inflight.wrap(e.obs.wrap(app.Handler())), m, nil
}

// manifest is the host's manifest: the file's when there is one — what
// ready carries, if anything, must then be the same manifest — else
// ready's.
func manifest(file, fromReady json.RawMessage) (*host.Manifest, error) {
	src := file
	switch {
	case len(file) > 0 && present(fromReady):
		same, err := sameJSON(file, fromReady)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, errors.New("the manifest ready carries isn't the manifest file's")
		}
	case len(file) == 0 && present(fromReady):
		src = fromReady
	case len(file) == 0:
		return nil, errors.New("no manifest: neither --manifest nor ready's params give one")
	}
	m, err := host.DecodeManifest(src)
	if err != nil {
		return nil, fmt.Errorf("the manifest: %w", err)
	}
	return m, nil
}

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

func sameJSON(a, b []byte) (bool, error) {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false, fmt.Errorf("the manifest file: %w", err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false, fmt.Errorf("ready's manifest: %w", err)
	}
	return reflect.DeepEqual(x, y), nil
}

// NewApp is the web app serving m's routes, its components bridged by b:
// each route a GET page whose render is the route's component, routed,
// in its layouts (the route's chain) in a bare HTML document — served,
// joined and broadcast to as any page. A route's guards run before its
// page renders, on its request, its join and each navigation to it, as
// a Go page's GuardOf does (guardPage).
// The manifest's stylesheet (css), when it names one, is the app's: every
// page links it, as a Go app's (csshook.File). Its islands, when it has
// them, are served as a Go app's built islands (islandhook.Dir).
// When b takes update (host.UpdateBridge) a page's tag takes a patch
// (host.URLPatch): a navigation to another URL of its route keeps the
// instance and updates it; otherwise every navigation mounts afresh.
// A manifest with upload fields has the app's upload route answered by
// its host.Uploads (uploads.go).
func NewApp(m *host.Manifest, b host.HostBridge, opts ...web.Option) (*web.App, error) {
	app, _, err := newApp(m, b, newLimits(store.NewMemory(nil), nil, nil), opts...)
	return app, err
}

func newApp(m *host.Manifest, b host.HostBridge, lim *limits, opts ...web.Option) (*web.App, *host.App, error) {
	var ha *host.App
	if lim != nil && hasEventLimits(m) {
		// a page's live events count against its route's limit (ratelimit.go)
		b = limitedBridge{b, lim, func(p string) (string, *host.Limit) {
			if ha == nil {
				return "", nil
			}
			return ha.RouteLimit(p)
		}}
	}
	ha, err := host.NewApp(m, b)
	if err != nil {
		return nil, nil, err
	}
	_, updates := b.(host.UpdateBridge)
	base := append([]web.Option{web.Only("none"), web.NoDotEnv(), web.NoTailwind()}, cronOptions(m)...)
	if m.CSS != "" {
		base = append(base, csshook.File(m.CSS).(web.Option))
	}
	if m.Islands != nil {
		base = append(base, islandhook.Dir(m.Islands.Dir, m.PlacedIslands()).(web.Option))
	}
	base = append(base, rawOptions(m, b, lim)...) // raw.go
	base = append(base, web.ContextProcessors(contextProcessors(m, ha, b)...))
	base = append(base, hostOptions(ha, m)...)
	base = append(base, formsConfig(m)...) // forms.go
	base = append(base, apiOptions(m)...)  // api.go
	app := web.New(append(base, opts...)...)
	var head []ui.Node
	if m.UsesKit() {
		head = append(head, serveKitStyles(app))
	}
	// presence diffs ride the app's broadcasts, and so its relay
	ha.Publish = app.Broadcast
	for _, r := range m.Routes {
		c := ha.Component(r.Component)
		site := "host:" + m.Name + "." + c.Name
		app.Get(muxPattern(r.Path), func(ctx context.Context) (ui.Node, error) {
			if err := lim.page(ctx, r.Path, r.Limit); err != nil { // ratelimit.go
				return nil, err
			}
			if err := gatePage(ctx, r.Auth); err != nil { // identity.go
				return nil, err
			}
			if err := guardPage(ctx, ha, r.Path); err != nil {
				return nil, err
			}
			if c.IsStatic() { // a document: no instance kept, no runtime (live: false)
				return document(m, pageTitle(ctx, b, m, c, r), ha.Tag(r.Path).Static(), head...), nil
			}
			tag := &ui.ComponentNode{Site: site, Props: ha.Tag(r.Path), Routed: true}
			if u := ui.PageURL(ctx); updates && u != nil {
				_, params, _ := ha.Match(u.Path)
				joinhook.TakesPatch(ctx, tag.Props, host.URLPatch{URL: u.RequestURI(), Params: params})
			}
			var page ui.Node = tag
			if ls := ha.LiveLayoutsOf(r.Path); len(ls) > 0 {
				names := make([]string, len(ls))
				for i, l := range ls {
					names[i] = l.Name
				}
				keys, slot := web.HostLayouts(ctx, names)
				page = host.NestLive(ls, b, keys, ui.Keyed(slot, tag))
			}
			return document(m, pageTitle(ctx, b, m, c, r), page, head...), nil
		}, web.RouteName(r.Name)) // routes.go
	}
	registerEndpoints(app, m, b, lim)
	registerCrons(app, m, b)
	if _, ok := uploadField(m); ok {
		serveUploads(app, ha.Uploads())
	}
	if err := mountAssets(app, m.Assets); err != nil {
		return nil, nil, err
	}
	if err := app.Build(); err != nil {
		return nil, nil, err
	}
	return app, ha, nil
}

// muxPattern is a manifest route's path as the router's pattern: its
// segments match whole, so one ending in / (the root among them) matches
// only itself.
func muxPattern(p string) string {
	if strings.HasSuffix(p, "/") {
		return p + "{$}"
	}
	return p
}

// document is the page's document (title.go): the manifest's lang on
// <html>, its head after the engine's <meta> tags, the page's <title>
// and extra (the kit's stylesheet).
func document(m *host.Manifest, title string, page ui.Node, extra ...ui.Node) ui.Node {
	head := []ui.Node{ui.El("meta", []ui.Attr{{Name: "charset", Value: "utf-8"}}),
		ui.El("meta", []ui.Attr{{Name: "name", Value: "viewport"}, {Name: "content", Value: "width=device-width, initial-scale=1"}}),
		ui.El("title", nil, ui.Text(title))}
	head = append(head, extra...)
	if h := m.HeadNode(); h != nil {
		head = append(head, h)
	}
	var attrs []ui.Attr
	if m.Lang != "" {
		attrs = []ui.Attr{{Name: "lang", Value: m.Lang}}
	}
	return ui.El("html", attrs, ui.El("head", nil, head...), ui.El("body", nil, page))
}

// v0 is a bridge as protocol v0 has it, whatever the one inside takes:
// no update. It answers guard as the one inside does (guards.go).
type v0 struct{ host.HostBridge }

// update is b's update call: b must be an UpdateBridge, as the bridges
// wrapping another are only when it is.
func update(ctx context.Context, b host.HostBridge, req host.UpdateRequest) (host.StateResult, error) {
	ub, ok := b.(host.UpdateBridge)
	if !ok {
		return host.StateResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no update"}
	}
	return ub.Update(ctx, req)
}

// tracker is a bridge keeping the sessions mounted in the host and not
// unmounted yet.
type tracker struct {
	host.HostBridge
	mu   sync.Mutex
	live map[string]string // session → its component
	idle chan struct{}     // closed when live empties
}

func (t *tracker) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	r, err := t.HostBridge.Mount(ctx, req)
	if err == nil {
		t.mu.Lock()
		t.live[req.Session] = req.Component
		t.mu.Unlock()
	}
	return r, err
}

// components are the components of the instances mounted and not
// unmounted yet, sorted.
func (t *tracker) components() []string {
	t.mu.Lock()
	out := make([]string, 0, len(t.live))
	for _, c := range t.live {
		out = append(out, c)
	}
	t.mu.Unlock()
	slices.Sort(out)
	return out
}

func (t *tracker) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	return update(ctx, t.HostBridge, req)
}

func (t *tracker) Unmount(ctx context.Context, req host.UnmountRequest) error {
	err := t.HostBridge.Unmount(ctx, req)
	t.mu.Lock()
	delete(t.live, req.Session)
	if len(t.live) == 0 && t.idle != nil {
		close(t.idle)
		t.idle = nil
	}
	t.mu.Unlock()
	return err
}

// wait returns once every mounted instance was unmounted, or ctx ends.
func (t *tracker) wait(ctx context.Context) {
	t.mu.Lock()
	if len(t.live) == 0 {
		t.mu.Unlock()
		return
	}
	if t.idle == nil {
		t.idle = make(chan struct{})
	}
	idle := t.idle
	t.mu.Unlock()
	select {
	case <-idle:
	case <-ctx.Done():
	}
}

// logged is a bridge logging what its host answered with an err frame:
// development verbosity.
type logged struct {
	host.HostBridge
	logf func(format string, args ...any)
}

func (l logged) note(method, comp string, err error) error {
	var he *host.Error
	if errors.As(err, &he) {
		l.logf("%s %s: the host answered %s: %s", method, comp, cmpCode(he.Code), he.Message)
	} else if err != nil && !errors.Is(err, context.Canceled) {
		l.logf("%s %s: %v", method, comp, err)
	}
	return err
}

func cmpCode(c string) string {
	if c == "" {
		return "an error"
	}
	return c
}

func (l logged) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	r, err := l.HostBridge.Mount(ctx, req)
	return r, l.note("mount", req.Component, err)
}

func (l logged) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	r, err := l.HostBridge.Event(ctx, req)
	return r, l.note("event "+req.Event+" of", req.Component, err)
}

func (l logged) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	r, err := l.HostBridge.Info(ctx, req)
	return r, l.note("info "+req.Topic+" to", req.Component, err)
}

func (l logged) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	r, err := update(ctx, l.HostBridge, req)
	return r, l.note("update", req.Component, err)
}

// sharedComponent is the first shared component of the manifest.
func sharedComponent(m *host.Manifest) (string, bool) {
	for _, c := range m.Components {
		if c != nil && c.Shared {
			return c.Name, true
		}
	}
	return "", false
}

// sharedComponent reports whether the app's manifest has a shared component
// of that name.
func (e *engine) sharedComponent(name string) bool {
	m := e.manifest.Load()
	if m == nil {
		return false
	}
	return slices.ContainsFunc(m.Components, func(c *host.Component) bool { return c != nil && c.Shared && c.Name == name })
}
