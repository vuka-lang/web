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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/csshook"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/joinhook"
)

// Config is what the engine runs with: cmd/vuka-engine's flags.
type Config struct {
	HostSock string // the host's unix socket (--host-sock)
	Manifest string // the manifest's file (--manifest); "" takes ready's
	Addr     string // where to serve (--addr); "" is ":" + $PORT, else ":8080"
	Dev      bool   // development (--dev): err frames logged, errors in responses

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
}

// publish's params.
type publishParams struct {
	Topic *string `json:"topic"`
	Data  any     `json:"data"`
}

type readyCall struct {
	params json.RawMessage
	caps   hostproto.Caps
	answer chan readyAnswer
}

type readyAnswer struct {
	addr string
	caps hostproto.Caps
	err  error
}

// engine is one run's state, shared by the run and its host's requests.
type engine struct {
	cfg  Config
	logf func(format string, args ...any)

	ready   chan readyCall
	stop    chan chan struct{}
	readied atomic.Bool
	app     atomic.Pointer[web.App]
	name    string   // the manifest's, once ready
	mounted *tracker // the instances mounted in the host, once ready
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
	e := &engine{cfg: cfg, logf: lg.Printf, ready: make(chan readyCall), stop: make(chan chan struct{}, 1)}
	if cfg.HostSock == "" {
		return errors.New("no host socket: --host-sock names the unix socket the host listens on")
	}
	var file []byte
	if cfg.Manifest != "" {
		var err error
		if file, err = os.ReadFile(cfg.Manifest); err != nil {
			return fmt.Errorf("the manifest: %w", err)
		}
	}
	sock, err := dial(ctx, cfg.HostSock, or(cfg.DialTimeout, 10*time.Second))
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
	srv, ln, err := e.start(ctx, conn, file, rc.params, rc.caps)
	if err != nil {
		rc.answer <- readyAnswer{err: err}
		dctx, done := context.WithTimeout(context.Background(), time.Second)
		conn.Drain(dctx) // the reply reaches the host before the socket closes
		done()
		return err
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	rc.answer <- readyAnswer{addr: ln.Addr().String(), caps: rc.caps}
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
	sctx, cancel := context.WithTimeout(context.Background(), or(cfg.ShutdownTimeout, 10*time.Second))
	defer cancel()
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	err = errors.Join(serveErr, srv.Shutdown(sctx), e.app.Load().Stop(sctx))
	if stopped != nil {
		// the pages closing unmount their instances: those reach the host
		// before stop's reply
		e.mounted.wait(sctx)
		close(stopped)   // stop's reply goes out…
		conn.Drain(sctx) // …before the socket closes
	}
	return err
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// dial connects to the host's socket, trying again while it isn't there
// yet (the host may still be setting it up) until timeout.
func dial(ctx context.Context, path string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	for {
		c, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connecting to the host at %s: %w", path, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// handle answers the host's requests: ready, publish, stop.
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
		return readyResult{Addr: a.addr, Caps: a.caps.List()}, nil
	case "publish":
		app := e.app.Load()
		if app == nil {
			return nil, &host.Error{Code: "not_ready", Message: "publish before ready was answered"}
		}
		var p publishParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if p.Topic == nil {
			return nil, &host.Error{Code: "bad_params", Message: "publish: no topic"}
		}
		if err := app.Broadcast(ctx, *p.Topic, p.Data); err != nil {
			return nil, err
		}
		return nil, nil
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

// start builds the host's app from its manifest and listens on the
// address: what ready answers. The host's components are bridged to it
// with the caps it declared: an UpdateBridge only for a host taking
// update, so that without it a patch mounts afresh.
func (e *engine) start(ctx context.Context, conn *hostproto.Conn, file, fromReady json.RawMessage, caps hostproto.Caps) (*http.Server, net.Listener, error) {
	m, err := manifest(file, fromReady)
	if err != nil {
		return nil, nil, err
	}
	if r, ok := guardedRoute(m); ok && !caps.Guards {
		return nil, nil, fmt.Errorf("the manifest's route %s names guards, and the host didn't declare the %q cap: a host answering the guard call lists it in ready's caps", r, hostproto.CapGuards)
	}
	e.mounted = &tracker{HostBridge: hostproto.Bridge{C: conn, Caps: caps}, live: map[string]bool{}}
	var bridge host.HostBridge = e.mounted
	if e.cfg.Dev {
		bridge = logged{bridge, e.logf}
	}
	if !caps.Update {
		bridge = v0{bridge}
	}
	e.name = m.Name
	app, err := NewApp(m, bridge)
	if err != nil {
		return nil, nil, err
	}
	if err := app.Start(ctx); err != nil {
		return nil, nil, err
	}
	addr := e.cfg.Addr
	if addr == "" {
		addr = ":8080"
		if p := os.Getenv("PORT"); p != "" {
			addr = ":" + p
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		app.Stop(context.Background())
		return nil, nil, err
	}
	e.app.Store(app)
	return &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 10 * time.Second}, ln, nil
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
// page links it, as a Go app's (csshook.File).
// When b takes update (host.UpdateBridge) a page's tag takes a patch
// (host.URLPatch): a navigation to another URL of its route keeps the
// instance and updates it; otherwise every navigation mounts afresh.
func NewApp(m *host.Manifest, b host.HostBridge, opts ...web.Option) (*web.App, error) {
	ha, err := host.NewApp(m, b)
	if err != nil {
		return nil, err
	}
	_, updates := b.(host.UpdateBridge)
	base := []web.Option{web.Only("none"), web.NoDotEnv(), web.NoTailwind(), web.NoCrons()}
	if m.CSS != "" {
		base = append(base, csshook.File(m.CSS).(web.Option))
	}
	app := web.New(append(base, opts...)...)
	for _, r := range m.Routes {
		c := ha.Component(r.Component)
		site := "host:" + m.Name + "." + c.Name
		title := m.Name
		app.Get(muxPattern(r.Path), func(ctx context.Context) (ui.Node, error) {
			if err := guardPage(ctx, ha, r.Path); err != nil {
				return nil, err
			}
			tag := &ui.ComponentNode{Site: site, Props: ha.Tag(r.Path), Routed: true}
			if u := ui.PageURL(ctx); updates && u != nil {
				_, params, _ := ha.Match(u.Path)
				joinhook.TakesPatch(ctx, tag.Props, host.URLPatch{URL: u.RequestURI(), Params: params})
			}
			return document(title, tag), nil
		}, web.RouteName(m.Name+"."+c.Name+":"+r.Path))
	}
	registerEndpoints(app, m, b)
	if err := app.Build(); err != nil {
		return nil, err
	}
	return app, nil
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

func document(title string, page ui.Node) ui.Node {
	return ui.El("html", nil,
		ui.El("head", nil, ui.El("meta", []ui.Attr{{Name: "charset", Value: "utf-8"}}),
			ui.El("meta", []ui.Attr{{Name: "name", Value: "viewport"}, {Name: "content", Value: "width=device-width, initial-scale=1"}}),
			ui.El("title", nil, ui.Text(title))),
		ui.El("body", nil, page))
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
	live map[string]bool
	idle chan struct{} // closed when live empties
}

func (t *tracker) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	r, err := t.HostBridge.Mount(ctx, req)
	if err == nil {
		t.mu.Lock()
		t.live[req.Session] = true
		t.mu.Unlock()
	}
	return r, err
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
