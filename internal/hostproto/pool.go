package hostproto

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Caller is what a Bridge calls its host over: one connection (*Conn), or
// a Pool of them.
type Caller interface {
	Call(ctx context.Context, method string, params, result any) error
	NotifyAsync(method string, params any)
}

var (
	_ Caller = (*Conn)(nil)
	_ Caller = (*Pool)(nil)
)

// Pool is the engine's calls over several connections to one host: a host
// serving its app from several processes, each holding one connection
// (host-engine.md, "Several host processes"). The host holds no state
// between calls, so any connection may take any call; the pool schedules
// them as Go's scheduler does goroutines:
//
//   - one ready queue: a call takes the connection with the fewest calls in
//     flight among those under their concurrency (SetTarget); when every
//     connection is full, or none is connected, it waits in arrival order
//     for the first to free;
//   - per-session order: a call naming a session (its params' "session")
//     waits until the session's previous call was answered, so a page's
//     calls reach the host one at a time in the order they were made —
//     whichever process answers each. load (a deferred group) is ordered
//     behind nothing, as hosts run it beside its session's calls;
//   - affinity as a preference: among the connections tied for fewest calls,
//     the one that answered the session's last call takes the next.
//
// With a target of one connection (a host that never asked for more) the
// pool is its one connection: calls go straight to it, pipelined as on a
// lone Conn, and order is the host's to keep. The sessions' calls in
// flight are counted all the same, so a pool grown later orders a session's
// next call behind those already sent.
type Pool struct {
	mu       sync.Mutex
	members  []*member
	target   int
	limit    int // calls in flight per connection once scheduled; 0: no limit
	waiters  []*waiter
	sessions map[string]*session
	affinity map[string]*member
	closed   bool

	async sync.WaitGroup // NotifyAsync's sends, for Flush
}

type member struct {
	c        *Conn
	inflight int
}

type waiter struct {
	ch   chan *member
	pref *member
}

type session struct {
	inflight int
	waiters  []chan struct{}
}

// NewPool is a pool of one connection, c, with a target of one.
func NewPool(c *Conn) *Pool {
	return &Pool{members: []*member{{c: c}}, target: 1, sessions: map[string]*session{}, affinity: map[string]*member{}}
}

// SetTarget sets how many connections the pool is to hold and how many
// calls each may have in flight once there are several (0: no limit).
func (p *Pool) SetTarget(n, limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.target, p.limit = max(n, 1), max(limit, 0)
	p.dispatch()
}

// Target is how many connections the pool is to hold.
func (p *Pool) Target() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.target
}

// Len is how many connections the pool holds.
func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.members)
}

// Conns are the pool's connections.
func (p *Pool) Conns() []*Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Conn, len(p.members))
	for i, m := range p.members {
		out[i] = m.c
	}
	return out
}

// Add puts c in the pool: calls waiting for a connection take it.
func (p *Pool) Add(c *Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		c.Close()
		return
	}
	p.members = append(p.members, &member{c: c})
	p.dispatch()
}

// Remove takes c out of the pool: new calls go to the others. Its calls
// in flight end with its closing (ErrClosed).
func (p *Pool) Remove(c *Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, m := range p.members {
		if m.c == c {
			p.members = append(p.members[:i:i], p.members[i+1:]...)
			for s, a := range p.affinity {
				if a == m {
					delete(p.affinity, s)
				}
			}
			return
		}
	}
}

// Close fails the calls waiting for a connection, and every later one,
// with ErrClosed. It closes no connection.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for _, w := range p.waiters {
		w.ch <- nil
	}
	p.waiters = nil
}

// Flush returns once NotifyAsync's sends are written, or ctx ends.
func (p *Pool) Flush(ctx context.Context) {
	done := make(chan struct{})
	go func() { p.async.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Pending is the work the connections' Drain waits for, summed.
func (p *Pool) Pending() int {
	n := 0
	for _, c := range p.Conns() {
		n += c.Pending()
	}
	return n
}

func (p *Pool) scheduled() bool { return p.target > 1 || len(p.members) > 1 }

// Call sends method with params over one of the pool's connections and
// decodes its reply into result, as Conn.Call.
func (p *Pool) Call(ctx context.Context, method string, params, result any) error {
	key := SessionKey(params)
	if err := p.enter(ctx, key, method != "load"); err != nil {
		return err
	}
	defer p.leave(key)
	m, err := p.acquire(ctx, key)
	if err != nil {
		return err
	}
	defer p.release(m)
	return m.c.Call(ctx, method, params, result)
}

// NotifyAsync sends method with params without waiting for its reply, as
// Conn.NotifyAsync: an unmount, which follows its session's calls (and
// ends the session's affinity).
func (p *Pool) NotifyAsync(method string, params any) {
	key := SessionKey(params)
	p.mu.Lock()
	if !p.scheduled() && len(p.members) == 1 {
		c := p.members[0].c
		delete(p.affinity, key)
		p.mu.Unlock()
		c.NotifyAsync(method, params)
		return
	}
	p.mu.Unlock()
	p.async.Add(1)
	go func() {
		defer p.async.Done()
		ctx := context.Background()
		if err := p.enter(ctx, key, true); err != nil {
			return
		}
		defer p.leave(key)
		m, err := p.acquire(ctx, key)
		if err != nil {
			return
		}
		defer p.release(m)
		m.c.Notify(method, params)
		if key != "" {
			p.mu.Lock()
			delete(p.affinity, key)
			p.mu.Unlock()
		}
	}()
}

// enter counts a call of the session key in flight; when the pool is
// scheduled and ordered is set, it first waits for the session's calls in
// flight to be answered, in arrival order.
func (p *Pool) enter(ctx context.Context, key string, ordered bool) error {
	if key == "" {
		return nil
	}
	p.mu.Lock()
	s := p.sessions[key]
	if s == nil {
		s = &session{}
		p.sessions[key] = s
	}
	if !ordered || !p.scheduled() || (s.inflight == 0 && len(s.waiters) == 0) {
		s.inflight++
		p.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	s.waiters = append(s.waiters, ch)
	p.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		for i, w := range s.waiters {
			if w == ch {
				s.waiters = append(s.waiters[:i:i], s.waiters[i+1:]...)
				p.mu.Unlock()
				return ctx.Err()
			}
		}
		p.mu.Unlock()
		// granted as ctx ended: hand the turn on
		p.leave(key)
		return ctx.Err()
	}
}

func (p *Pool) leave(key string) {
	if key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[key]
	if s == nil {
		return
	}
	s.inflight--
	if s.inflight > 0 {
		return
	}
	if len(s.waiters) > 0 {
		ch := s.waiters[0]
		s.waiters = s.waiters[1:]
		s.inflight = 1
		close(ch)
		return
	}
	delete(p.sessions, key)
}

// acquire is the connection a call goes over: the session's preferred one
// when it is among the least busy, else a least busy one; it waits while
// every connection is full or none is connected.
func (p *Pool) acquire(ctx context.Context, key string) (*member, error) {
	p.mu.Lock()
	pref := p.affinity[key]
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if len(p.waiters) == 0 {
		if m := p.pick(pref); m != nil {
			m.inflight++
			if key != "" && p.scheduled() {
				p.affinity[key] = m
			}
			p.mu.Unlock()
			return m, nil
		}
	}
	w := &waiter{ch: make(chan *member, 1), pref: pref}
	p.waiters = append(p.waiters, w)
	p.mu.Unlock()
	select {
	case m := <-w.ch:
		if m == nil {
			return nil, ErrClosed
		}
		if key != "" {
			p.mu.Lock()
			p.affinity[key] = m
			p.mu.Unlock()
		}
		return m, nil
	case <-ctx.Done():
		p.mu.Lock()
		for i, x := range p.waiters {
			if x == w {
				p.waiters = append(p.waiters[:i:i], p.waiters[i+1:]...)
				p.mu.Unlock()
				return nil, ctx.Err()
			}
		}
		p.mu.Unlock()
		if m := <-w.ch; m != nil {
			p.release(m)
		}
		return nil, ctx.Err()
	}
}

func (p *Pool) release(m *member) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m.inflight--
	p.dispatch()
}

// pick is the member a call takes now, nil when every one is full: the
// least busy, pref among those tied. Called with mu held.
func (p *Pool) pick(pref *member) *member {
	var best *member
	for _, m := range p.members {
		if p.limit > 0 && p.scheduled() && m.inflight >= p.limit {
			continue
		}
		if m.c.closing() {
			continue
		}
		if best == nil || m.inflight < best.inflight {
			best = m
		}
	}
	if best != nil && pref != nil && pref != best && pref.inflight == best.inflight && p.has(pref) &&
		(p.limit == 0 || !p.scheduled() || pref.inflight < p.limit) && !pref.c.closing() {
		return pref
	}
	return best
}

func (p *Pool) has(m *member) bool {
	for _, x := range p.members {
		if x == m {
			return true
		}
	}
	return false
}

// dispatch hands free connections to the calls waiting, oldest first.
// Called with mu held.
func (p *Pool) dispatch() {
	for len(p.waiters) > 0 {
		w := p.waiters[0]
		m := p.pick(w.pref)
		if m == nil {
			return
		}
		m.inflight++
		p.waiters = p.waiters[1:]
		w.ch <- m
	}
}

// closing reports whether c is closed, without blocking.
func (c *Conn) closing() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// SessionKey is the session a call's params name ("session"), "" for
// none: what the pool orders a page's calls by.
func SessionKey(params any) string {
	switch r := params.(type) {
	case host.MountRequest:
		return r.Session
	case host.EventRequest:
		return r.Session
	case host.InfoRequest:
		return r.Session
	case host.UpdateRequest:
		return r.Session
	case host.UnmountRequest:
		return r.Session
	case host.ChangeRequest:
		return r.Session
	case host.LoadRequest:
		return r.Session
	case nil:
		return ""
	}
	v := reflect.ValueOf(params)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Map && v.Type().Key().Kind() == reflect.String {
		if e := v.MapIndex(reflect.ValueOf("session")); e.IsValid() {
			if s, ok := e.Interface().(string); ok {
				return s
			}
		}
		return ""
	}
	if v.Kind() != reflect.Struct {
		return ""
	}
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Type.Kind() == reflect.String && strings.Split(f.Tag.Get("json"), ",")[0] == "session" {
			return v.Field(i).String()
		}
	}
	return ""
}

// written is a handler's result that wants to know its reply was written.
type written interface{ written() }

type afterWrite struct {
	v    any
	then func()
}

func (a afterWrite) MarshalJSON() ([]byte, error) { return json.Marshal(a.v) }
func (a afterWrite) written()                     { a.then() }

// AfterWrite is a handler's result v whose reply, once written, calls
// then: a connection taking calls only after the reply that readies it
// is on the wire ahead of them.
func AfterWrite(v any, then func()) any { return afterWrite{v, then} }

// ReplyWritten runs res's AfterWrite hook, if it carries one: what a
// transport that hands a result over without writing a frame — the
// in-process paths — calls once the result has passed to its taker, as a
// connection calls it once the reply is on the wire.
func ReplyWritten(res any) {
	if w, ok := res.(written); ok {
		w.written()
	}
}
