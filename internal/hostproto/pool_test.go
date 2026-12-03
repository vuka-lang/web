package hostproto

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
)

// poolPeer is one host process: a connection whose handler records what
// it took and holds each call until release.
type poolPeer struct {
	engine *Conn
	host   *Conn
	mu     sync.Mutex
	took   []string
	hold   chan struct{}
	n      atomic.Int32
}

func newPoolPeer(t *testing.T, hold bool) *poolPeer {
	t.Helper()
	a, b := net.Pipe()
	p := &poolPeer{}
	if hold {
		p.hold = make(chan struct{})
	}
	p.host = New(b, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		var r struct {
			Session string `json:"session"`
			Seq     int    `json:"seq"`
		}
		json.Unmarshal(params, &r)
		p.n.Add(1)
		p.mu.Lock()
		p.took = append(p.took, method+":"+r.Session)
		p.mu.Unlock()
		if p.hold != nil {
			<-p.hold
		}
		return map[string]any{"seq": r.Seq}, nil
	})
	p.engine = New(a, nil)
	t.Cleanup(func() { p.engine.Close(); p.host.Close() })
	return p
}

type seqReq struct {
	Session string `json:"session"`
	Seq     int    `json:"seq"`
}

func TestSessionKey(t *testing.T) {
	for _, c := range []struct {
		params any
		want   string
	}{
		{host.EventRequest{Session: "a"}, "a"},
		{host.MountRequest{Session: "m"}, "m"},
		{host.UnmountRequest{Session: "u"}, "u"},
		{&host.InfoRequest{Session: "i"}, "i"},
		{seqReq{Session: "s"}, "s"},
		{map[string]any{"session": "x"}, "x"},
		{map[string]any{"other": 1}, ""},
		{host.GuardRequest{}, ""},
		{nil, ""},
		{3, ""},
	} {
		if got := SessionKey(c.params); got != c.want {
			t.Errorf("SessionKey(%#v) = %q, want %q", c.params, got, c.want)
		}
	}
}

// Calls go to the least busy connection; a session's calls wait for its
// previous one, whichever connection took it, and run in order.
func TestPoolSchedules(t *testing.T) {
	a, b := newPoolPeer(t, true), newPoolPeer(t, true)
	p := NewPool(a.engine)
	p.SetTarget(2, 0)
	p.Add(b.engine)

	var wg sync.WaitGroup
	results := make(chan int, 8)
	call := func(session string, seq int) {
		defer wg.Done()
		var r struct{ Seq int }
		if err := p.Call(context.Background(), "event", seqReq{session, seq}, &r); err != nil {
			t.Error(err)
		}
		results <- r.Seq
	}
	wg.Add(2)
	go call("s1", 1)
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 1 })
	go call("s2", 1)
	waitN(t, func() bool { return a.n.Load() == 1 && b.n.Load() == 1 }) // one each: the least busy
	// s1's second call waits for its first, though a connection is free
	wg.Add(1)
	go call("s1", 2)
	time.Sleep(30 * time.Millisecond)
	if n := a.n.Load() + b.n.Load(); n != 2 {
		t.Fatalf("s1's second call went out before its first was answered: %d calls taken", n)
	}
	close(a.hold)
	close(b.hold)
	wg.Wait()
	close(results)
	if n := a.n.Load() + b.n.Load(); n != 3 {
		t.Fatalf("%d calls taken", n)
	}
}

// With a limit, a call waits for a connection to free when all are full,
// in arrival order; Close fails the waiting.
func TestPoolLimitAndClose(t *testing.T) {
	a := newPoolPeer(t, true)
	p := NewPool(a.engine)
	p.SetTarget(2, 1)
	done := make(chan error, 3)
	go func() { done <- p.Call(context.Background(), "event", seqReq{"x", 1}, nil) }()
	waitN(t, func() bool { return a.n.Load() == 1 })
	go func() { done <- p.Call(context.Background(), "event", seqReq{"y", 1}, nil) }()
	time.Sleep(30 * time.Millisecond)
	if a.n.Load() != 1 {
		t.Fatal("a call went over a full connection")
	}
	// a second process joins: the waiting call takes it
	b := newPoolPeer(t, false)
	p.Add(b.engine)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if b.n.Load() != 1 {
		t.Fatalf("the joining connection took %d calls", b.n.Load())
	}
	// both full: a call waits, and Close fails it
	b.hold = make(chan struct{})
	go func() { done <- p.Call(context.Background(), "event", seqReq{"z", 1}, nil) }()
	waitN(t, func() bool { return b.n.Load() == 2 })
	go func() { done <- p.Call(context.Background(), "event", seqReq{"w", 1}, nil) }()
	time.Sleep(20 * time.Millisecond)
	p.Close()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("a waiting call after Close: %v", err)
	}
	close(a.hold)
	close(b.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), "event", seqReq{"v", 1}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("a call after Close: %v", err)
	}
}

// A call waiting for its session gives up with its context, and the
// session's next call still runs.
func TestPoolSessionWaitCancelled(t *testing.T) {
	a, b := newPoolPeer(t, true), newPoolPeer(t, false)
	p := NewPool(a.engine)
	p.SetTarget(2, 0)
	p.Add(b.engine)
	first := make(chan error, 1)
	go func() { first <- p.Call(context.Background(), "event", seqReq{"s", 1}, nil) }()
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Call(ctx, "event", seqReq{"s", 2}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a call waiting for its session: %v", err)
	}
	close(a.hold)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := p.Call(context.Background(), "event", seqReq{"s", 3}, nil); err != nil {
		t.Fatal(err)
	}
}

// load isn't ordered behind its session's calls; one connection's pool
// pipelines as the connection does.
func TestPoolUnorderedAndSingle(t *testing.T) {
	a, b := newPoolPeer(t, true), newPoolPeer(t, true)
	p := NewPool(a.engine)
	p.SetTarget(2, 0)
	p.Add(b.engine)
	go p.Call(context.Background(), "event", seqReq{"s", 1}, nil)
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 1 })
	go p.Call(context.Background(), "load", seqReq{"s", 2}, nil)
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 2 })
	close(a.hold)
	close(b.hold)

	c := newPoolPeer(t, true)
	one := NewPool(c.engine)
	go one.Call(context.Background(), "event", seqReq{"s", 1}, nil)
	go one.Call(context.Background(), "event", seqReq{"s", 2}, nil)
	waitN(t, func() bool { return c.n.Load() == 2 }) // pipelined: the host orders them
	close(c.hold)
}

// An unmount follows its session's call in flight.
func TestPoolNotifyOrdered(t *testing.T) {
	a, b := newPoolPeer(t, true), newPoolPeer(t, false)
	p := NewPool(a.engine)
	p.SetTarget(2, 0)
	p.Add(b.engine)
	done := make(chan error, 1)
	go func() { done <- p.Call(context.Background(), "event", seqReq{"s", 1}, nil) }()
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 1 })
	p.NotifyAsync("unmount", seqReq{"s", 2})
	time.Sleep(30 * time.Millisecond)
	if a.n.Load()+b.n.Load() != 1 {
		t.Fatal("the unmount went out before its session's call was answered")
	}
	close(a.hold)
	<-done
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p.Flush(ctx)
	waitN(t, func() bool { return a.n.Load()+b.n.Load() == 2 })
}

func waitN(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
