package hostengine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The call timeout and the stuck-process watchdog (#241). Every host call
// except job (a job's own timeout bounds it, jobs.go) runs under a
// deadline — [server] call_timeout, --call-timeout over it, 60s unset, 0
// for none — so a handler that never returns holds no page, pool slot or
// request forever: the call fails with an error naming the handler,
// through the normal error table (an endpoint answers 504, an event is an
// error reply, the page keeping its state). The host may still be running
// the handler; the engine never retries the call.
//
// Past a deadline the engine tells a wedged process from a slow call on a
// process still answering: it pings the connection the call went over.
// Hosts answer ping on the connection's reader, never a worker thread —
// the Python SDK does this deliberately so a busy process still answers
// readiness checks — so any reply within stuckPing (a host predating ping
// answers unknown_method, which proves the reader alive too) means the
// process reads frames: busy, not stuck. No reply means it can't read at
// all (native code holding the interpreter, a frozen or deadlocked
// process). A stuck connection after the first is closed, exactly the
// crash path of host-engine.md "Several host processes": its calls in
// flight fail (not retried — a handler might not be idempotent), the
// engine dials again, and the host hands the new connection to a
// replacement process. The first connection is the host's main process —
// closing it is the host gone — so it is only reported, loudly; the
// health endpoint's own host ping says the same. A deadline the caller
// brought (a job's timeout) probes the same way, so the watchdog covers
// jobs without a second mechanism.

// The [server] key, read as the other production settings are
// (serversettings.go).
const keyCallTimeout = "server.call_timeout"

// defaultCallTimeout bounds a host call when nothing sets call_timeout.
// Work that legitimately runs longer belongs in a job, whose own timeout
// defaults to ten minutes.
const defaultCallTimeout = 60 * time.Second

// stuckPing is how long a probed connection has to answer ping before its
// process counts as stuck. The reader answers at once; seconds of slack
// cover a loaded machine, never a worker's long handler.
var stuckPing = 5 * time.Second

// callTimeout is the app's call timeout: --call-timeout, else [server]
// call_timeout, else defaultCallTimeout; 0 (or "off") is none.
func callTimeout(cfg Config, hosted bool) (time.Duration, error) {
	if s := strings.TrimSpace(cfg.CallTimeout); s != "" {
		if strings.EqualFold(s, "off") {
			return 0, nil
		}
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return 0, fmt.Errorf(`--call-timeout: a duration ("30s", "2m"), or off`)
		}
		return d, nil
	}
	if hosted {
		v, ok, err := setting(keyCallTimeout, reflect.TypeFor[time.Duration]())
		if err != nil {
			return 0, err
		}
		if ok {
			d := v.(time.Duration)
			if d < 0 {
				return 0, fmt.Errorf("%s (%s): a duration, or 0 for none", keyCallTimeout, settingFrom(keyCallTimeout, false, ""))
			}
			return d, nil
		}
	}
	return defaultCallTimeout, nil
}

// timedCaller runs each call under the call timeout and hands a passed
// deadline — its own or the caller's — to the watchdog.
type timedCaller struct {
	hostproto.Caller
	d  time.Duration // 0: no deadline of its own (a caller's still probes)
	wd *watchdog
	// values: the base caller hands the context to the host as Go values
	// (an in-process Direct caller), so re-rooting the call keeps them —
	// the embedded contract is that a call's context carries the
	// request's (or the socket-upgrade's) values. A framed caller carries
	// none, and the fresh root avoids touching a caller's own context —
	// one that tracks its reads on one goroutine — from the timer's.
	values bool
}

func (t timedCaller) Call(ctx context.Context, method string, params, result any) error {
	// The caller's ctx may be a context that tracks its reads on one
	// goroutine (a render's): deriving a child from it would watch its
	// Done from another goroutine. So the call runs under a context of
	// the engine's own, following the caller's Done channel — taken once,
	// here, on the caller's goroutine — and the caller's ctx methods are
	// only ever called from this goroutine, as the call did before.
	parentDone := ctx.Done()
	root := context.Background()
	if t.values {
		root = context.WithoutCancel(ctx) // the values, not the lifetime
	}
	var cctx context.Context
	var cancel context.CancelFunc
	timed := t.d > 0 && method != "job" // a job's own timeout bounds it
	if timed {
		cctx, cancel = context.WithTimeout(root, t.d)
	} else {
		cctx, cancel = context.WithCancel(root)
	}
	defer cancel()
	if parentDone != nil {
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-parentDone:
				cancel()
			case <-stop:
			}
		}()
	}
	var note *hostproto.ConnNote
	if !t.values { // an in-process host has no connection to note
		cctx, note = hostproto.AdoptConnNote(ctx, cctx)
	}
	err := t.Caller.Call(cctx, method, params, result)
	if err == nil || !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err // the host's answer, or the connection's own failure
	}
	ended := false
	select {
	case <-parentDone:
		ended = true
	default:
	}
	var c *hostproto.Conn
	if note != nil {
		c = note.Conn()
	}
	if c != nil && (!ended || errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		// a deadline passed — the call timeout's, or the caller's own (a
		// job's): ask the connection's process whether it still answers
		t.wd.probe(c, callLabel(method, params))
	}
	if ended {
		return ctx.Err() // the caller gave up: its error, as before
	}
	if c == nil {
		return &host.Error{Code: "timeout", Message: fmt.Sprintf("%s waited %s for a host process: every process was full the whole time", callLabel(method, params), t.d)}
	}
	return &host.Error{Code: "timeout", Message: fmt.Sprintf("%s passed the call timeout (%s): a slow handler, or a stuck process; work this long belongs in a job", callLabel(method, params), t.d)}
}

// callLabel names what a call runs, for its timeout's error: the handler
// as the app knows it.
func callLabel(method string, params any) string {
	switch r := params.(type) {
	case host.MountRequest:
		return "mounting " + r.Component
	case host.EventRequest:
		return fmt.Sprintf("the event %s of %s", r.Event, r.Component)
	case host.InfoRequest:
		return "the info handler of " + r.Component
	case host.UpdateRequest:
		return "updating " + r.Component
	case host.ChangeRequest:
		return "the on_change of " + r.Component
	case host.LoadRequest:
		return fmt.Sprintf("loading the deferred group %s of %s", r.Group, r.Component)
	case host.GuardRequest:
		return "the guard " + r.Guard
	case host.ContextRequest:
		return "the template variable " + r.Name
	case host.Request:
		return fmt.Sprintf("the endpoint %s %s", r.Method, r.Endpoint)
	case host.RawRequest:
		return "the raw prefix " + r.Prefix
	case hostproto.CronRequest:
		return "the cron " + r.Name
	}
	return "the " + method + " call"
}

// watchdog probes the connection a passed deadline names and closes it
// when its process is stuck, so the host replaces it as it would a crash.
type watchdog struct {
	replaceable func(c *hostproto.Conn) bool // a connection after the first
	logf        func(format string, args ...any)

	mu      sync.Mutex
	probing map[*hostproto.Conn]bool
}

// probe pings c, once however many deadlines pass meanwhile, and closes
// it when nothing answers within stuckPing; why names the call that
// passed its deadline.
func (w *watchdog) probe(c *hostproto.Conn, why string) {
	if w == nil {
		return
	}
	select {
	case <-c.Done():
		return // closed already: its calls failed with it
	default:
	}
	w.mu.Lock()
	if w.probing == nil {
		w.probing = map[*hostproto.Conn]bool{}
	}
	if w.probing[c] {
		w.mu.Unlock()
		return
	}
	w.probing[c] = true
	w.mu.Unlock()
	go func() {
		defer func() {
			w.mu.Lock()
			delete(w.probing, c)
			w.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), stuckPing)
		defer cancel()
		err := c.Call(ctx, "ping", struct{}{}, nil)
		if err == nil || errors.Is(err, hostproto.ErrClosed) {
			return // alive, or gone on its own
		}
		var he *host.Error
		if errors.As(err, &he) {
			return // any reply, unknown_method too, proves the reader alive
		}
		select {
		case <-c.Done():
			return
		default:
		}
		if !w.replaceable(c) {
			w.logf("the host's main process is stuck (%s passed its deadline and ping went unanswered for %s): the engine keeps its connection — restart the host", why, stuckPing)
			return
		}
		w.logf("a host process is stuck (%s passed its deadline and ping went unanswered for %s): closing its connection — its calls in flight fail, and the host's replacement takes a new one", why, stuckPing)
		c.Close()
	}()
}
