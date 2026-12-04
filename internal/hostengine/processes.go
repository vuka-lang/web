package hostengine

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Several host processes (host-engine.md, "Several host processes"): a
// host serving its app from N processes asks for N connections with the
// processes call. The engine keeps that many open to the host's socket —
// the first, ready's, and N-1 more it dials, each beginning with the
// host's ready for the same app — and schedules its calls over all of
// them (hostproto.Pool): any connection takes any call, a session's calls
// stay one at a time in order. A connection other than the first closing
// is a process gone: the engine dials again, and the host's replacement
// takes the connection. The first closing is the host gone, as with one
// connection.

// maxProcesses bounds the processes call's count.
const maxProcesses = 1024

// processes is the engine's connections to its host beyond the first.
type processes struct {
	mu      sync.Mutex
	pool    *hostproto.Pool
	res     readyResult     // ready's reply, which each later connection's ready gets
	man     json.RawMessage // the app's manifest, which theirs must be
	file    []byte          // --manifest's, when given
	filling bool
	halted  bool
	more    chan struct{} // a connection is wanted: the filler looks
	halt    chan struct{} // closed by stop: no more dialing
	extra   map[*hostproto.Conn]bool
}

// caller is the pool over the engine's first connection, conn: what the
// bridges call the host over.
func (e *engine) caller(conn *hostproto.Conn) *hostproto.Pool {
	p := &e.procs
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pool == nil {
		p.pool = hostproto.NewPool(conn)
		pool := p.pool
		go func() {
			// the first connection closing is the host gone: calls waiting
			// for a connection fail at once, as on a lone closed one
			<-conn.Done()
			pool.Close()
		}()
		p.more = make(chan struct{}, 1)
		p.halt = make(chan struct{})
		p.extra = map[*hostproto.Conn]bool{}
	}
	return p.pool
}

// readied keeps ready's reply and the manifest it served, for the later
// connections' ready.
func (p *processes) readied(res readyResult, fromReady json.RawMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.res = res
	if len(p.file) > 0 {
		p.man = p.file
	} else {
		p.man = fromReady
	}
}

// processesParams are the processes call's: how many connections the host
// serves, and how many calls each may have in flight (0: no limit).
type processesParams struct {
	Count       *int `json:"count"`
	Concurrency int  `json:"concurrency"`
}

type processesResult struct {
	Count int `json:"count"`
}

// processesCall answers the host's processes call.
func (e *engine) processesCall(params json.RawMessage) (any, error) {
	p := &e.procs
	if e.app.Load() == nil || p.pool == nil {
		return nil, &host.Error{Code: "not_ready", Message: "processes before ready was answered"}
	}
	var pp processesParams
	if err := decodeParams(params, &pp); err != nil {
		return nil, err
	}
	if pp.Count == nil || *pp.Count < 1 || *pp.Count > maxProcesses {
		return nil, &host.Error{Code: "bad_params", Message: fmt.Sprintf("processes: count is a whole number from 1 to %d", maxProcesses)}
	}
	if pp.Concurrency < 0 {
		return nil, &host.Error{Code: "bad_params", Message: "processes: concurrency is 0 (no limit) or more"}
	}
	p.pool.SetTarget(*pp.Count, pp.Concurrency)
	p.mu.Lock()
	start := !p.filling && !p.halted
	p.filling = p.filling || start
	p.mu.Unlock()
	if start {
		go e.fill()
	}
	p.want()
	if *pp.Count > 1 {
		e.logf("the host serves from %d processes", *pp.Count)
	}
	return processesResult{Count: *pp.Count}, nil
}

func (p *processes) want() {
	select {
	case p.more <- struct{}{}:
	default:
	}
}

// fill keeps the pool at its target: dials the host's socket for each
// connection missing, until stop.
func (e *engine) fill() {
	p := &e.procs
	backoff := 50 * time.Millisecond
	for {
		for p.pool.Len() >= p.pool.Target() {
			select {
			case <-p.more:
			case <-p.halt:
				return
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-p.halt:
				cancel()
			case <-ctx.Done():
			}
		}()
		sock, err := dial(ctx, e.cfg.HostSock, or(e.cfg.DialTimeout, 10*time.Second))
		if err != nil {
			cancel()
			if p.stopped() {
				return
			}
			e.logf("a host process: %v; trying again", err)
			select {
			case <-time.After(backoff):
			case <-p.halt:
				return
			}
			backoff = min(backoff*2, time.Second)
			continue
		}
		joined, refused := make(chan struct{}), make(chan string, 1)
		c := hostproto.New(sock, e.joinHandler(joined, refused))
		timer := time.NewTimer(or(e.cfg.ReadyTimeout, 30*time.Second))
		select {
		case <-joined:
			backoff = 50 * time.Millisecond
			p.mu.Lock()
			p.extra[c] = true
			p.mu.Unlock()
			p.pool.Add(c)
			go e.watch(c)
		case why := <-refused:
			e.logf("a host process refused: %s", why)
			dctx, done := context.WithTimeout(context.Background(), time.Second)
			c.Drain(dctx) // the err reply reaches the process
			done()
			backoff = refusedBackoff
		case <-c.Done():
			e.logf("a host process closed its connection before ready: %v", c.Err())
		case <-timer.C:
			e.logf("a host process sent no ready")
			c.Close()
		case <-p.halt:
			c.Close()
		}
		timer.Stop()
		cancel()
		if backoff == refusedBackoff {
			select {
			case <-time.After(backoff):
			case <-p.halt:
				return
			}
			backoff = 50 * time.Millisecond
		}
	}
}

// refusedBackoff is the wait before dialing again after a process's ready
// was refused: a host serving another app keeps being refused.
const refusedBackoff = 5 * time.Second

// watch takes a later connection out of the pool when it closes, and has
// the filler dial again unless the engine is stopping.
func (e *engine) watch(c *hostproto.Conn) {
	p := &e.procs
	<-c.Done()
	p.pool.Remove(c)
	p.mu.Lock()
	delete(p.extra, c)
	p.mu.Unlock()
	if p.stopped() {
		return
	}
	e.logf("a host process's connection closed (%v): connecting again", c.Err())
	p.want()
}

// replaceable reports whether c is a connection after the first: one the
// watchdog may close for the host to replace (calltimeout.go).
func (p *processes) replaceable(c *hostproto.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.extra[c]
}

func (p *processes) stopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.halted
}

// joinHandler answers a later connection's requests: its first is the
// host's ready, for the app the first connection readied — answered as
// that was, and the connection joins the pool (joined closed) once the
// reply is written — then the requests any connection makes.
func (e *engine) joinHandler(joined chan struct{}, refused chan<- string) hostproto.Handler {
	var readied atomic.Bool
	refuse := func(msg string) error {
		select {
		case refused <- msg:
		default:
		}
		return &host.Error{Code: "ready_failed", Message: msg}
	}
	return func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method != "ready" {
			if !readied.Load() {
				return nil, &host.Error{Code: "not_ready", Message: method + " before ready: a host process's connection begins with ready"}
			}
			return e.handle(ctx, method, params)
		}
		if !readied.CompareAndSwap(false, true) {
			return nil, &host.Error{Code: "already_ready", Message: "ready was sent already"}
		}
		var rp readyParams
		if err := decodeParams(params, &rp); err != nil {
			return nil, err
		}
		p := &e.procs
		p.mu.Lock()
		res, man := p.res, p.man
		p.mu.Unlock()
		if present(rp.Manifest) && len(man) > 0 {
			same := string(rp.Manifest) == string(man)
			if !same {
				var err error
				if same, err = sameJSON(man, rp.Manifest); err != nil {
					return nil, refuse(err.Error())
				}
			}
			if !same {
				return nil, refuse("a host process's manifest isn't the app's: every process serves the app the first readied")
			}
		}
		if hostproto.ParseCaps(rp.Caps) != e.caps {
			return nil, refuse("a host process's caps aren't the first's: every process serves the app the first readied")
		}
		return hostproto.AfterWrite(res, func() { close(joined) }), nil
	}
}

// halt stops dialing: the engine is stopping.
func (p *processes) stopping() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.halt != nil && !p.halted {
		close(p.halt)
	}
	p.halted = true
}

// flush returns once the unmounts the pool sends are written, or ctx ends.
func (p *processes) flush(ctx context.Context) {
	if p.pool != nil {
		p.pool.Flush(ctx)
	}
}

// pending is the frames the later connections have not written yet.
func (p *processes) pending() int {
	n := 0
	for _, c := range p.conns() {
		n += c.Pending()
	}
	return n
}

func (p *processes) conns() []*hostproto.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*hostproto.Conn, 0, len(p.extra))
	for c := range p.extra {
		out = append(out, c)
	}
	return out
}

// finish drains the later connections (their replies written, stop's
// among them when a later connection sent it) and closes them, and fails
// the calls still waiting for a connection.
func (p *processes) finish(ctx context.Context) {
	var wg sync.WaitGroup
	for _, c := range p.conns() {
		wg.Add(1)
		go func() { defer wg.Done(); c.Drain(ctx) }()
	}
	wg.Wait()
	if p.pool != nil {
		p.pool.Close()
	}
}
