package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/conformance"
	"github.com/vuka-lang/web/v2/engine"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// InProcHost runs a corpus app the way an embedding Go program does: the
// reference host's interpreter behind a host.HostBridge, the engine built
// from it as a library (the engine package), its handler served on the
// case's address. No socket, no child process. Frames runs the same host
// over host protocol v0 frames on an in-memory pipe instead of direct
// calls — the framed path, byte for byte.
type InProcHost struct {
	Frames bool
}

func (r InProcHost) Start(ctx context.Context, dir, addr string, dev bool) (Running, error) {
	b, err := os.ReadFile(filepath.Join(dir, "app.json"))
	if err != nil {
		return nil, err
	}
	var app conformance.App
	if err := json.Unmarshal(b, &app); err != nil {
		return nil, fmt.Errorf("app.json: %v", err)
	}
	h := &refHost{app: app, dir: dir, dev: dev, store: map[string]any{}, out: &output{}, engUp: make(chan struct{}), confUp: make(chan struct{})}
	for k, v := range app.Store {
		h.store[k] = clone(v)
	}
	manifest, err := buildManifest(&app, dir)
	if err != nil {
		return nil, err
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	// as the socketed in-process path does (refhost.go): the web app's
	// development behaviours key off the environment
	if dev {
		os.Setenv("VUKA_DEV", "1")
	} else {
		os.Unsetenv("VUKA_DEV")
	}
	e, err := engine.New(ctx, engine.Config{
		Manifest:        mb,
		Host:            hostproto.Bridge{C: serveCaller{h}, Caps: hostproto.ParseCaps(refCaps)},
		Caps:            refCaps,
		Dev:             dev,
		Log:             log.New(h.out, "vuka-engine: ", 0),
		ShutdownTimeout: 2 * time.Second,
		Frames:          r.Frames,
	})
	if err != nil {
		return nil, fmt.Errorf("engine.New: %v\n%s", err, h.out.String())
	}
	h.attachEngine(e)
	h.attachConfig(e.Config())
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		e.Close(context.Background())
		return nil, err
	}
	srv := &http.Server{Handler: e.Handler()}
	go srv.Serve(ln)
	return &inprocRunning{e: e, srv: srv, out: h.out}, nil
}

// serveCaller is a hostproto.Caller over the reference host's own frame
// handler: the params marshalled once, as a framed call would send them,
// so the interpreter answers exactly what it answers over a socket.
type serveCaller struct{ h *refHost }

func (c serveCaller) Call(ctx context.Context, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	res, err := c.h.serve(ctx, method, raw)
	if err != nil {
		return err
	}
	// a frame's write is the hand-off here (hostproto.AfterWrite: the
	// reference host's streams pump once the reply is out)
	defer hostproto.ReplyWritten(res)
	if result == nil || res == nil {
		return nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

func (c serveCaller) NotifyAsync(method string, params any) {
	go c.Call(context.Background(), method, params, nil)
}

type inprocRunning struct {
	e   *engine.Engine
	srv *http.Server
	out *output
}

func (r *inprocRunning) Exited() <-chan struct{} { return r.e.Done() }
func (r *inprocRunning) Output() string          { return r.out.String() }

func (r *inprocRunning) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r.srv.Shutdown(ctx)
	r.e.Close(ctx)
}
