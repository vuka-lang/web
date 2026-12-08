package conformance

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
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
	"github.com/vuka-lang/web/v2/internal/hostengine"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// RefHost is the reference host: a stub SDK in Go that builds the
// manifest of a corpus app (its templates compiled in process, as `vuka
// ir` compiles them), runs the engine in process on a unix socket it
// owns, and answers the engine's calls by interpreting the app's
// operations over raw frames. It is what the corpus is checked against,
// and the smallest picture of what a host SDK does.
type RefHost struct {
	// Engine, when set, is the engine's binary, spawned as an SDK spawns
	// it; empty runs the engine in process.
	Engine string

	// tamper, when set, changes each answer before it is sent: a broken
	// host, for the runner's own tests.
	tamper func(method string, p map[string]any, res any) any
}

func (r RefHost) Start(ctx context.Context, dir, addr string, dev bool) (Running, error) {
	b, err := os.ReadFile(filepath.Join(dir, "app.json"))
	if err != nil {
		return nil, err
	}
	var app conformance.App
	if err := json.Unmarshal(b, &app); err != nil {
		return nil, fmt.Errorf("app.json: %v", err)
	}
	h := &refHost{app: app, dir: dir, dev: dev, store: map[string]any{}, out: &output{}, tamper: r.tamper, engUp: make(chan struct{}), confUp: make(chan struct{})}
	for k, v := range app.Store {
		h.store[k] = clone(v)
	}
	manifest, err := buildManifest(&app, dir)
	if err != nil {
		return nil, err
	}
	sockDir, err := os.MkdirTemp("", "vkr") // short: a socket path has a length limit
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(sockDir, "host.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		os.RemoveAll(sockDir)
		return nil, err
	}
	run := &refRunning{done: make(chan struct{}), out: h.out}
	engineDone := make(chan error, 1)
	if r.Engine != "" {
		stop, err := spawnEngine(r.Engine, sock, addr, dev, h.out, engineDone)
		if err != nil {
			ln.Close()
			os.RemoveAll(sockDir)
			return nil, err
		}
		run.kill = stop
	} else {
		if dev {
			os.Setenv("VUKA_DEV", "1")
		} else {
			os.Unsetenv("VUKA_DEV")
		}
		ectx, cancel := context.WithCancel(context.Background())
		run.kill = cancel
		go func() {
			engineDone <- hostengine.Run(ectx, hostengine.Config{HostSock: sock, Addr: addr, Dev: dev, Log: log.New(h.out, "vuka-engine: ", 0), ShutdownTimeout: 2 * time.Second})
		}()
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	var conn net.Conn
	select {
	case conn = <-accepted:
	case err := <-engineDone:
		ln.Close()
		os.RemoveAll(sockDir)
		return nil, fmt.Errorf("the engine ended: %v\n%s", err, h.out.String())
	case <-time.After(20 * time.Second):
		ln.Close()
		os.RemoveAll(sockDir)
		run.kill()
		return nil, errors.New("the engine never connected")
	}
	ln.Close()
	h.conn = hostproto.New(conn, h.serve)
	h.attachEngine(h.conn)
	run.conn = h.conn
	var ready map[string]any
	if err := h.conn.Call(ctx, "ready", map[string]any{"manifest": manifest, "caps": refCaps}, &ready); err != nil {
		h.conn.Close()
		run.kill()
		os.RemoveAll(sockDir)
		return nil, fmt.Errorf("ready: %v\n%s", err, h.out.String())
	}
	cfg, _ := ready["config"].(map[string]any)
	h.attachConfig(cfg)
	go func() {
		err := <-engineDone
		if err != nil {
			fmt.Fprintf(h.out, "the engine: %v\n", err)
		}
		os.RemoveAll(sockDir)
		close(run.done)
	}()
	return run, nil
}

// refCaps are the caps the reference host declares: all of them.
var refCaps = []string{
	"update", "resubscribe", "endpoints", "guards", "layouts", "streams", "presence",
	"uploads", "errors", "flash", "session", "config", "context", "bind", "kit", "push",
	"form_errors", "deferred", "crons", "identity", "cache", "stream", "raw",
	"jobs", "signals",
}

type refRunning struct {
	conn *hostproto.Conn
	kill func()
	done chan struct{}
	out  *output
}

func (r *refRunning) Exited() <-chan struct{} { return r.done }
func (r *refRunning) Output() string          { return r.out.String() }

func (r *refRunning) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	r.conn.Call(ctx, "stop", map[string]any{}, nil)
	cancel()
	r.conn.Close()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		r.kill()
		<-r.done
	}
}

// engineCaller is the host→engine side the interpreter's operations use:
// a *hostproto.Conn over the socket, or an in-process engine (inproc.go).
type engineCaller interface {
	Call(ctx context.Context, method string, params, result any) error
}

// refHost answers the engine's calls for one app.
type refHost struct {
	app    conformance.App
	dir    string
	dev    bool
	tamper func(method string, p map[string]any, res any) any
	conn   *hostproto.Conn
	out    *output

	mu    sync.Mutex
	store map[string]any

	// the engine and its config come after the engine has started, and its
	// crons and streams call the host from then on: they wait for both
	eng     engineCaller
	config  map[string]any
	engUp   chan struct{}
	confUp  chan struct{}
	engOnce sync.Once
	cfgOnce sync.Once
}

// attachEngine is the engine the host calls back.
func (h *refHost) attachEngine(e engineCaller) {
	h.mu.Lock()
	h.eng = e
	h.mu.Unlock()
	h.engOnce.Do(func() { close(h.engUp) })
}

// attachConfig is the config the engine answered ready with.
func (h *refHost) attachConfig(c map[string]any) {
	h.mu.Lock()
	h.config = c
	h.mu.Unlock()
	h.cfgOnce.Do(func() { close(h.confUp) })
}

var errNoEngine = errors.New("conformance: the engine isn't attached")

type noEngine struct{}

func (noEngine) Call(context.Context, string, any, any) error { return errNoEngine }

// engine is the attached engine, once it is: a call that comes before (a
// cron firing as the engine starts) waits for it.
func (h *refHost) engine() engineCaller {
	select {
	case <-h.engUp:
	case <-time.After(20 * time.Second):
		return noEngine{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.eng
}

// conf is the engine's config, waited for as engine is.
func (h *refHost) conf() map[string]any {
	select {
	case <-h.confUp:
	case <-time.After(20 * time.Second):
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.config
}

func (h *refHost) page(name string) (*conformance.Page, error) {
	for i := range h.app.Pages {
		if h.app.Pages[i].Name == name {
			return &h.app.Pages[i], nil
		}
	}
	return nil, &host.Error{Code: "unknown_component", Message: "no component " + name}
}

type params = map[string]any

// serve is the host's side of the socket: a call by method, its params
// as JSON, answered with a result or an error frame.
func (h *refHost) serve(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var p params
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &host.Error{Code: "bad_params", Message: err.Error()}
	}
	res, err := h.answer(ctx, method, p)
	if h.tamper != nil && err == nil {
		var sent params // the params as the engine sent them
		json.Unmarshal(raw, &sent)
		res = h.tamper(method, sent, res)
	}
	return res, err
}

func (h *refHost) answer(ctx context.Context, method string, p params) (any, error) {
	switch method {
	case "mount":
		return h.lifecycle(ctx, p, "mount")
	case "event":
		return h.event(ctx, p)
	case "info":
		return h.lifecycle(ctx, p, "info")
	case "update":
		return h.lifecycle(ctx, p, "update")
	case "change":
		return h.lifecycle(ctx, p, "change")
	case "load":
		return h.lifecycle(ctx, p, "load")
	case "unmount":
		return map[string]any{}, nil
	case "guard":
		return h.guard(ctx, p)
	case "request":
		return h.request(ctx, p)
	case "context":
		return h.context(p)
	case "cron":
		return h.cron(ctx, p)
	case "job":
		return h.job(ctx, p) // refjobs.go
	case "load_user":
		return h.loadUser(p)
	case "request_raw", "stream_cancel": // refstream.go
		return h.rawCall(ctx, method, p)
	}
	return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
}

func str(v any) string { s, _ := v.(string); return s }

// lifecycle answers mount, info, update, change and load: the page's
// operations for the call, on the state the engine sent.
func (h *refHost) lifecycle(ctx context.Context, p params, call string) (any, error) {
	pg, err := h.page(str(p["component"]))
	if err != nil {
		return nil, err
	}
	st, _ := p["state"].(map[string]any)
	if st == nil {
		st = map[string]any{}
	}
	if call == "mount" {
		for _, f := range pg.Fields {
			if _, ok := st[f.Name]; !ok && hostKind(f.Kind) {
				st[f.Name] = defaultOf(f)
			}
		}
	}
	e := h.env(ctx, p, pg, st, call)
	var ops []conformance.Op
	switch call {
	case "mount":
		ops = pg.Mount
	case "info":
		ops = pg.Info
		e.data = p["data"]
	case "update":
		ops = pg.Update
	case "change":
		ops = pg.OnChange
	case "load":
		ops = pg.Loads[str(p["group"])]
	}
	if err := e.run(ops); err != nil {
		return nil, err
	}
	return e.result(call), nil
}

func (h *refHost) event(ctx context.Context, p params) (any, error) {
	pg, err := h.page(str(p["component"]))
	if err != nil {
		return nil, err
	}
	name := str(p["event"])
	var ev *conformance.Event
	for i := range pg.Events {
		if pg.Events[i].Name == name {
			ev = &pg.Events[i]
		}
	}
	if ev == nil {
		return nil, &host.Error{Code: "unknown_event", Message: pg.Name + " has no event " + name}
	}
	st, _ := p["state"].(map[string]any)
	sent, _ := json.Marshal(st)
	e := h.env(ctx, p, pg, st, "event")
	args, _ := p["args"].([]any)
	if ev.Form != nil {
		form := map[string]any{}
		var fv map[string]any
		if len(args) > 0 {
			fv, _ = args[0].(map[string]any)
		}
		for _, f := range ev.Form {
			v, err := convert(fv[f.Name], f.Kind)
			if err != nil {
				return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s.%s(%s): %v", pg.Name, name, f.Name, err)}
			}
			form[f.Name] = v
		}
		e.args = form
	} else {
		if len(args) > len(ev.Params) {
			return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s.%s takes %d arguments, not %d", pg.Name, name, len(ev.Params), len(args))}
		}
		for i, prm := range ev.Params {
			var a any
			if i < len(args) {
				a = args[i]
			}
			v, err := convert(a, prm.Kind)
			if err != nil {
				return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s.%s(%s): %v", pg.Name, name, prm.Name, err)}
			}
			e.args[prm.Name] = v
		}
	}
	e.uploads, _ = p["uploads"].(map[string]any)
	if err := e.run(ev.Do); err != nil {
		return nil, err
	}
	res := e.result("event")
	if e.out.errors != nil {
		// a refused submit keeps the state as it was sent
		var orig map[string]any
		json.Unmarshal(sent, &orig)
		res["state"] = orig
	}
	return res, nil
}

func (h *refHost) guard(ctx context.Context, p params) (any, error) {
	name := str(p["guard"])
	for _, g := range h.app.Guards {
		if g.Name != name {
			continue
		}
		st, _ := p["state"].(map[string]any)
		e := h.env(ctx, p, nil, st, "guard")
		if err := e.run(g.Do); err != nil {
			return nil, err
		}
		res := map[string]any{}
		switch {
		case e.out.redirect != "":
			res["redirect"] = e.out.redirect
		case e.out.refuse != nil:
			res["error"] = e.out.refuse
		default:
			res["ok"] = true
		}
		if len(e.out.flash) > 0 {
			res["flash"] = e.out.flash
		}
		return res, nil
	}
	return nil, &host.Error{Code: "unknown_guard", Message: "no guard " + name}
}

func (h *refHost) request(ctx context.Context, p params) (any, error) {
	path, method := str(p["endpoint"]), str(p["method"])
	for _, ep := range h.app.Endpoints {
		if ep.Path != path || ep.Method != method {
			continue
		}
		e := h.env(ctx, p, nil, nil, "request")
		e.req = p
		if err := e.run(ep.Do); err != nil {
			return nil, err
		}
		res := map[string]any{"status": 204}
		if r := e.out.respond; r != nil {
			res = r
		}
		if w := e.out.sessionWrite(); w != nil {
			res["session"] = w
		}
		if len(e.out.flash) > 0 {
			res["flash"] = e.out.flash
		}
		return h.streamOut(e, res), nil // refstream.go
	}
	return nil, &host.Error{Code: "not_found", Message: "no endpoint " + method + " " + path}
}

func (h *refHost) context(p params) (any, error) {
	name := str(p["name"])
	for _, pr := range h.app.Context {
		if pr.Name != name {
			continue
		}
		if pr.Count != "" {
			h.mu.Lock()
			h.store[pr.Count] = num(h.store[pr.Count]) + 1
			h.mu.Unlock()
		}
		e := h.env(context.Background(), p, nil, nil, "context")
		v, err := e.eval(pr.Value)
		if err != nil {
			return nil, err
		}
		return map[string]any{"values": v}, nil
	}
	return nil, &host.Error{Code: "unknown_variable", Message: "no variable " + name}
}

func (h *refHost) cron(ctx context.Context, p params) (any, error) {
	name := str(p["name"])
	for _, c := range h.app.Crons {
		if c.Name == name {
			e := h.env(ctx, p, nil, nil, "cron")
			if err := e.run(c.Do); err != nil {
				return nil, err
			}
			return map[string]any{}, nil
		}
	}
	return nil, &host.Error{Code: "unknown_cron", Message: "no cron " + name}
}

func (h *refHost) loadUser(p params) (any, error) {
	u, ok := h.app.Users[str(p["id"])]
	if !ok {
		return map[string]any{"user": nil}, nil
	}
	rec := map[string]any{"id": str(p["id"])}
	var perms []any
	for k, v := range u {
		if k == "perms" {
			perms, _ = v.([]any)
			continue
		}
		rec[k] = v
	}
	res := map[string]any{"user": rec}
	if perms != nil {
		res["perms"] = perms
	}
	return res, nil
}

// hostKind is whether a field of the kind is the host's state.
func hostKind(k string) bool {
	switch k {
	case "signal", "stream", "presence", "upload":
		return false
	}
	return true
}

func defaultOf(f conformance.Field) any {
	if f.Default != nil {
		return clone(f.Default)
	}
	switch f.Kind {
	case "int", "float":
		return 0.0
	case "string", "html":
		return ""
	case "bool":
		return false
	}
	return nil
}

func clone(v any) any {
	b, _ := json.Marshal(v)
	var out any
	json.Unmarshal(b, &out)
	return out
}

func num(v any) float64 {
	f, _ := v.(float64)
	return f
}

// spawnEngine starts the engine's binary on the socket, as an SDK does.
func spawnEngine(bin, sock, addr string, dev bool, out io.Writer, done chan<- error) (func(), error) {
	h := CommandHost{Argv: []string{bin, "--host-sock", sock, "--addr", addr}}
	if dev {
		h.Argv = append(h.Argv, "--dev")
	}
	r, err := h.Start(context.Background(), "", addr, dev)
	if err != nil {
		return nil, err
	}
	c := r.(*command)
	go func() {
		<-c.done
		io.WriteString(out, c.Output())
		done <- nil
	}()
	return func() { kill(c.cmd) }, nil
}
