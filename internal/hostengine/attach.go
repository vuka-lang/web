package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// InProcess is a host in the engine's own process, for Attach. One of two
// shapes:
//   - Bridge (with Manifest and Caps): the host as Go calls, no frames —
//     hostproto.Direct, with its read-only/ownership contract.
//   - RWC: the engine's end of a connection speaking host protocol v0 —
//     one side of a net.Pipe, usually — over which the host sends ready
//     as a socketed host does.
type InProcess struct {
	Bridge   host.HostBridge
	Manifest json.RawMessage
	Caps     hostproto.Caps

	RWC io.ReadWriteCloser
}

// Attached is an engine attached to an in-process host: Run without the
// socket and without the listener. Its app serves through Handler,
// mounted on whatever server the embedding program runs; Close is the
// graceful stop that a socketed host's stop call performs. Config.Addr,
// Health and Metrics don't apply: the embedding program owns the
// listeners.
type Attached struct {
	e       *engine
	srv     *http.Server // never served: carries the shutdown's hooks
	handler http.Handler
	conn    *hostproto.Conn // frame shape; nil for a Bridge
	config  map[string]any

	done chan struct{}
	err  error // the shutdown's, set before done closes

	closing sync.Once
}

// Attach builds the engine over an in-process host and returns once its
// app serves: the Run of an embedded engine. It ends — shutting down
// gracefully — on Close, on ctx ending, on a frame host's stop call or
// its RWC closing. ctx also bounds the attach itself.
func Attach(ctx context.Context, cfg Config, in InProcess) (*Attached, error) {
	if cfg.Dev {
		// the web app's development behaviours key off the process's
		// environment, as cmd/vuka-engine --dev sets it; an embedding
		// program in development is a development process
		os.Setenv("VUKA_DEV", "1")
	}
	lg := cfg.Log
	if lg == nil {
		lg = log.New(os.Stderr, "vuka-engine: ", log.LstdFlags)
	}
	e := &engine{cfg: cfg, logf: lg.Printf, ready: make(chan readyCall), stop: make(chan chan struct{}, 1), kv: newKVCache()}
	a := &Attached{e: e, done: make(chan struct{})}
	var file []byte
	if cfg.Manifest != "" {
		var err error
		if file, err = os.ReadFile(cfg.Manifest); err != nil {
			return nil, fmt.Errorf("the manifest: %w", err)
		}
		e.procs.file = file
	}
	fail := func(err error) (*Attached, error) {
		e.procs.stopping()
		if a.conn != nil {
			a.conn.Close()
		}
		return nil, err
	}
	switch {
	case in.RWC != nil:
		conn := hostproto.New(in.RWC, e.handle)
		a.conn = conn
		e.base = e.caller(conn)
		var rc readyCall
		timer := time.NewTimer(or(cfg.ReadyTimeout, 30*time.Second))
		defer timer.Stop()
		select {
		case rc = <-e.ready:
		case <-conn.Done():
			return fail(fmt.Errorf("the host closed the connection before ready: %v", conn.Err()))
		case <-timer.C:
			return fail(errors.New("the host sent no ready"))
		case <-ctx.Done():
			return fail(ctx.Err())
		}
		h, _, err := e.build(ctx, file, rc.params, rc.caps)
		if err != nil {
			rc.answer <- readyAnswer{err: err}
			dctx, done := context.WithTimeout(context.Background(), time.Second)
			conn.Drain(dctx) // the reply reaches the host before the connection closes
			done()
			return fail(err)
		}
		a.handler = h
		rc.answer <- readyAnswer{caps: rc.caps, config: e.config}
	case in.Bridge != nil:
		e.base = hostproto.Direct(in.Bridge)
		e.readied.Store(true) // ready came as Go values; a frame-shaped one would be a second
		h, _, err := e.build(ctx, file, in.Manifest, in.Caps)
		if err != nil {
			return fail(err)
		}
		a.handler = h
	default:
		return nil, errors.New("no host: InProcess takes a Bridge or an RWC")
	}
	a.config = e.config
	a.srv = &http.Server{Handler: a.handler}
	go a.watch(ctx)
	return a, nil
}

// watch is the attached engine's run: it waits for what ends the serving
// — Close (the stop channel), the frame host's stop call or its
// connection closing, or ctx — then shuts down as Run does.
func (a *Attached) watch(ctx context.Context) {
	var stopped chan struct{}
	if a.conn != nil {
		select {
		case stopped = <-a.e.stop:
		case <-a.conn.Done():
		case <-ctx.Done():
		}
	} else {
		select {
		case stopped = <-a.e.stop:
		case <-ctx.Done():
		}
	}
	a.err = a.e.shutdown(a.srv, a.conn, stopped)
	if a.conn != nil {
		a.conn.Close()
	}
	close(a.done)
}

// Handler is the app: pages, the live socket, the runtime's scripts,
// uploads and assets, to mount on any server — at the root, or under a
// prefix with http.StripPrefix.
func (a *Attached) Handler() http.Handler { return a.handler }

// Config is the app's configuration, resolved at attach: what ready's
// reply carries for a host with the config cap; nil without it.
func (a *Attached) Config() map[string]any { return a.config }

// Call is the host→engine side of the protocol — publish, read_upload,
// the cache, job and token calls, run_cron — by method, as a framed host
// sends them. params and result round-trip JSON, as a frame would.
func (a *Attached) Call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return &host.Error{Code: "bad_params", Message: err.Error()}
	}
	res, err := a.e.handle(ctx, method, raw)
	if err != nil {
		return err
	}
	if result == nil || res == nil {
		return nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

// OpenUpload is the read_upload call for a host in the engine's process:
// the file of an entry an event in flight was given, as a reader on the
// file kept, with read_upload's rules (gone, not_in_event) and its
// consumption: a file opened in an event that succeeds is removed.
func (a *Attached) OpenUpload(ref string) (io.ReadCloser, error) {
	ups := a.e.uploads.Load()
	if ups == nil {
		return nil, &host.Error{Code: "not_ready", Message: "an upload opened before the engine was ready"}
	}
	return ups.Open(ref)
}

// Done is closed once the engine has shut down, however that came about.
func (a *Attached) Done() <-chan struct{} { return a.done }

// Err is the shutdown's error, once Done is closed.
func (a *Attached) Err() error {
	select {
	case <-a.done:
		return a.err
	default:
		return nil
	}
}

// Close stops the engine as a host's stop call does: the graceful
// shutdown (Config.ShutdownTimeout), the live pages' unmounts reaching
// the host. It returns once the shutdown is done or ctx ends; the
// shutdown runs on regardless.
func (a *Attached) Close(ctx context.Context) error {
	a.closing.Do(func() {
		done := make(chan struct{})
		select {
		case a.e.stop <- done:
		case <-a.done:
		}
	})
	select {
	case <-a.done:
		return a.err
	case <-ctx.Done():
		return ctx.Err()
	}
}
