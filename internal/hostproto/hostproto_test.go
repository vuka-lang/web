package hostproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

func raw(body string) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	return append(b, body...)
}

func TestFrameRoundTrip(t *testing.T) {
	frames := []Frame{
		{ID: 1, Method: "mount", Params: json.RawMessage(`{"component":"Counter","session":"s","url":"/","state":{}}`)},
		{ID: 1, R: json.RawMessage(`{"state":{"count":0},"subscribe":["counts"]}`)},
		{ID: 18446744073709551615, Err: &host.Error{Code: "handler_failed", Message: "it <broke> & more"}},
		{ID: 2, R: json.RawMessage(`{}`)},
	}
	var buf bytes.Buffer
	for _, f := range frames {
		if err := WriteFrame(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range frames {
		got, err := ReadFrame(&buf)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("frame %d\ngot  %+v\nwant %+v", i, got, want)
		}
	}
	if _, err := ReadFrame(&buf); err != io.EOF {
		t.Fatalf("after the last frame: %v", err)
	}
	// the length is big-endian, the body one JSON object
	buf.Reset()
	WriteFrame(&buf, Frame{ID: 7, R: json.RawMessage(`{}`)})
	if want := raw(`{"id":7,"r":{}}`); !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("wire: %q, want %q", buf.Bytes(), want)
	}
}

func TestFrameErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []byte
		want error
	}{
		{"truncated header", []byte{0, 0}, io.ErrUnexpectedEOF},
		{"truncated body", raw(`{"id":1,"r":{}}`)[:8], io.ErrUnexpectedEOF},
		{"too long", binary.BigEndian.AppendUint32(nil, MaxFrame+1), ErrFrame},
		{"not JSON", raw(`{"id":`), ErrFrame},
		{"not an object", raw(`[1]`), ErrFrame},
		{"no id", raw(`{"method":"ready"}`), ErrFrame},
		{"negative id", raw(`{"id":-1,"r":{}}`), ErrFrame},
		{"empty method", raw(`{"id":1,"method":""}`), ErrFrame},
		{"request with r", raw(`{"id":1,"method":"x","r":{}}`), ErrFrame},
		{"reply with both", raw(`{"id":1,"r":{},"err":{"code":"x","message":"y"}}`), ErrFrame},
		{"reply with neither", raw(`{"id":1}`), ErrFrame},
	} {
		_, err := ReadFrame(bytes.NewReader(tc.in))
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

func FuzzDecodeFrame(f *testing.F) {
	for _, s := range []string{
		`{"id":1,"method":"mount","params":{"state":{}}}`,
		`{"id":2,"r":{"state":{"n":1}}}`,
		`{"id":3,"err":{"code":"c","message":"m"}}`,
		`{"id":4}`, `[]`, `{"id":"x"}`, ``,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		fr, err := DecodeFrame(body)
		if err != nil {
			return
		}
		// a frame that decodes is a request or a reply, and writes back
		// to a frame that decodes the same
		if fr.IsRequest() == (fr.R != nil || fr.Err != nil) {
			t.Fatalf("%q: %+v", body, fr)
		}
		var buf bytes.Buffer
		if err := WriteFrame(&buf, fr); err != nil {
			return
		}
		again, err := ReadFrame(&buf)
		if err != nil || again.ID != fr.ID || again.Method != fr.Method || (again.Err == nil) != (fr.Err == nil) {
			t.Fatalf("%q: rewritten %+v (%v)", body, again, err)
		}
	})
}

// pair is two connected ends over a real unix socket.
func pair(t *testing.T, a, b Handler) (*Conn, *Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	ca, err := net.Dial("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	cb := <-accepted
	x, y := New(ca, a), New(cb, b)
	t.Cleanup(func() { x.Close(); y.Close() })
	return x, y
}

// Requests interleave both ways and replies come out of order: each call
// gets its own reply by id.
func TestInterleavedCalls(t *testing.T) {
	release := make(chan struct{})
	slow := func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		var n int
		json.Unmarshal(params, &n)
		if method == "slow" {
			<-release
		}
		return map[string]int{"n": n * 10}, nil
	}
	engine, hostEnd := pair(t, slow, slow)

	var wg sync.WaitGroup
	results := make([]int, 20)
	for i := range results {
		wg.Go(func() {
			end, method := engine, "fast"
			if i%2 == 1 {
				end = hostEnd // the other side calls too, with its own ids
			}
			if i < 4 {
				method = "slow" // answered after later calls
			}
			var r struct{ N int }
			if err := end.Call(context.Background(), method, i, &r); err != nil {
				t.Error(err)
			}
			results[i] = r.N
		})
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, n := range results {
		if n != i*10 {
			t.Fatalf("call %d got %d", i, n)
		}
	}
}

func TestErrorReplies(t *testing.T) {
	h := func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "coded":
			return nil, &host.Error{Code: "handler_failed", Message: "the handler raised"}
		case "plain":
			return nil, errors.New("disk full")
		case "nil":
			return nil, nil
		}
		return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
	}
	a, _ := pair(t, nil, h)
	var he *host.Error
	err := a.Call(context.Background(), "coded", nil, nil)
	if !errors.As(err, &he) || *he != (host.Error{Code: "handler_failed", Message: "the handler raised"}) || he.PublicMessage() != "the handler raised" {
		t.Fatalf("coded: %#v", err)
	}
	if err := a.Call(context.Background(), "plain", nil, nil); !errors.As(err, &he) || he.Code != "internal" || he.Message != "disk full" {
		t.Fatalf("plain: %#v", err)
	}
	var r map[string]any
	if err := a.Call(context.Background(), "nil", nil, &r); err != nil || r == nil || len(r) != 0 {
		t.Fatalf("a nil result is {}: %v %#v", err, r)
	}
	if err := a.Call(context.Background(), "nope", nil, nil); !errors.As(err, &he) || he.Code != "unknown_method" {
		t.Fatalf("unknown: %#v", err)
	}
	// a side without a handler refuses every request
	_, b := pair(t, nil, nil)
	if err := b.Call(context.Background(), "mount", nil, nil); !errors.As(err, &he) || he.Code != "unknown_method" {
		t.Fatalf("no handler: %#v", err)
	}
}

// The peer closing fails the calls waiting and every later one, and ends
// the connection: Done closes, Err says why.
func TestPeerClose(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	a, b := pair(t, nil, func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-block
		return nil, nil
	})
	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- a.Call(context.Background(), "wait", nil, nil) }()
	}
	time.Sleep(50 * time.Millisecond)
	b.Close()
	for range 3 {
		select {
		case err := <-errs:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("a waiting call: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a waiting call never failed")
		}
	}
	select {
	case <-a.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not done")
	}
	if !errors.Is(a.Err(), io.EOF) {
		t.Fatalf("why: %v", a.Err())
	}
	if err := a.Call(context.Background(), "late", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("a later call: %v", err)
	}
	if err := a.Notify("late", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("a later notification: %v", err)
	}
}

// A protocol error from the peer closes the connection.
func TestProtocolErrorCloses(t *testing.T) {
	x, y := net.Pipe()
	c := New(x, nil)
	go y.Write(raw(`{"id":1,"r":{},"err":{"code":"a","message":"b"}}`))
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not closed")
	}
	if !errors.Is(c.Err(), ErrFrame) {
		t.Fatalf("why: %v", c.Err())
	}
}

func TestCallContext(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	a, _ := pair(t, nil, func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-block
		return nil, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := a.Call(ctx, "wait", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	// the connection stays usable
	select {
	case <-a.Done():
		t.Fatal("closed")
	default:
	}
}

// Drain lets the handlers running reply before it closes.
func TestDrain(t *testing.T) {
	release := make(chan struct{})
	a, b := pair(t, nil, func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		<-release
		return map[string]bool{"ok": true}, nil
	})
	got := make(chan error, 1)
	go func() {
		var r struct{ OK bool }
		err := a.Call(context.Background(), "stop", nil, &r)
		if err == nil && !r.OK {
			err = errors.New("no result")
		}
		got <- err
	}()
	time.Sleep(30 * time.Millisecond)
	drained := make(chan error, 1)
	go func() { drained <- b.Drain(context.Background()) }()
	time.Sleep(30 * time.Millisecond)
	close(release)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	<-b.Done()
}

// Bridge and Serve: the engine's HostBridge over the socket reaches a
// host's, the request and result types marshalled as they are.
func TestBridge(t *testing.T) {
	f := hosttest.NewFake(hosttest.Behaviors())
	engineEnd, _ := pair(t, nil, Serve(f))
	b := Bridge{C: engineEnd}
	ctx := context.Background()

	m, err := b.Mount(ctx, host.MountRequest{Component: "Counter", Session: "s1", URL: "/?x=1", State: map[string]any{}})
	if err != nil || !reflect.DeepEqual(m, host.MountResult{State: map[string]any{"count": float64(0)}, Subscribe: []string{"counts"}}) {
		t.Fatalf("mount: %+v %v", m, err)
	}
	ev, err := b.Event(ctx, host.EventRequest{Component: "Counter", Session: "s1", State: m.State, Event: "Add", Args: []any{2.0}})
	if err != nil || ev.State["count"] != 2.0 {
		t.Fatalf("event: %+v %v", ev, err)
	}
	var he *host.Error
	if _, err := b.Event(ctx, host.EventRequest{Component: "Counter", Session: "s1", State: ev.State, Event: "Fail", Args: []any{}}); !errors.As(err, &he) || he.Code != "handler_failed" || he.Message != "the handler raised" {
		t.Fatalf("a raising handler: %#v", err)
	}
	in, err := b.Info(ctx, host.InfoRequest{Component: "Counter", Session: "s1", State: ev.State, Topic: "counts", Data: 5.0})
	if err != nil || in.State["count"] != 7.0 {
		t.Fatalf("info: %+v %v", in, err)
	}
	if err := b.Unmount(ctx, host.UnmountRequest{Component: "Counter", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(f.CallsOf("unmount")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	calls := f.Calls()
	var methods []string
	for _, c := range calls {
		methods = append(methods, c.Method)
	}
	if strings.Join(methods, ",") != "mount,event,event,info,unmount" {
		t.Fatalf("calls: %v", methods)
	}
	if c := calls[0]; c.URL != "/?x=1" || c.Session != "s1" {
		t.Fatalf("mount call: %+v", c)
	}
	if c := calls[1]; !reflect.DeepEqual(c.Args, []any{2.0}) || !reflect.DeepEqual(c.State, map[string]any{"count": 0.0}) {
		t.Fatalf("event call: %+v", c)
	}
	if c := calls[4]; c.Component != "Counter" || c.Session != "s1" {
		t.Fatalf("unmount call: %+v", c)
	}
}

// goneRW is a peer that went away after sending: its frames are still to
// be read once the call's request was written (a reply comes after its
// request), every write fails (EPIPE), and reads after the first wait for
// a write to have failed.
type goneRW struct {
	frames  [][]byte
	asked   chan struct{}
	failed  chan struct{}
	askOnce sync.Once
	once    sync.Once
}

func (g *goneRW) Read(p []byte) (int, error) {
	<-g.asked
	if len(g.frames) == 0 {
		return 0, io.EOF
	}
	if len(g.frames) == 1 {
		<-g.failed // the last frame is read only after a write failed
	}
	n := copy(p, g.frames[0])
	if g.frames[0] = g.frames[0][n:]; len(g.frames[0]) == 0 {
		g.frames = g.frames[1:]
	}
	return n, nil
}

func (g *goneRW) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"method"`)) {
		g.askOnce.Do(func() { close(g.asked) })
		return len(p), nil // the call's own request went out before the peer left
	}
	g.once.Do(func() { close(g.failed) })
	return 0, errors.New("write: broken pipe")
}

func (g *goneRW) Close() error { return nil }

// A failed write — answering the peer's request after it closed — doesn't
// fail the calls waiting: their replies, sent before the peer went away,
// are still read (the race a host saw between stop's reply and the
// engine's close, answering its unmount).
func TestWriteErrorKeepsQueuedReplies(t *testing.T) {
	g := &goneRW{asked: make(chan struct{}), failed: make(chan struct{}), frames: [][]byte{
		raw(`{"id":1,"method":"unmount","params":{}}`), // the peer's request, answered into a closed socket
		raw(`{"id":1,"r":{"ok":true}}`),                // the reply to our call, already sent
	}}
	c := New(g, func(context.Context, string, json.RawMessage) (any, error) { return nil, nil })
	var r struct{ OK bool }
	if err := c.Call(context.Background(), "stop", nil, &r); err != nil || !r.OK {
		t.Fatalf("stop: %v %+v", err, r)
	}
	<-c.Done()
	if !errors.Is(c.Err(), io.EOF) {
		t.Fatalf("why: %v", c.Err())
	}
	if err := c.Notify("late", nil); err == nil {
		t.Fatal("a write after the failed one succeeded")
	}
}

// update over the socket, and results' subscribe kept only for a host
// declaring resubscribe; a host serving a bridge without update answers
// it unknown_method.
func TestBridgeUpdateAndCaps(t *testing.T) {
	if c := ParseCaps([]string{"resubscribe", "x", "update"}); c != (Caps{Update: true, Resubscribe: true}) || !reflect.DeepEqual(c.List(), []string{"update", "resubscribe"}) {
		t.Fatalf("caps %+v", c)
	}
	if l := ParseCaps(nil).List(); l == nil || len(l) != 0 {
		t.Fatalf("no caps: %#v", l)
	}
	bs := hosttest.Behaviors()
	item := bs["Item"]
	item.Update = func(st map[string]any, url string, params map[string]string) (map[string]any, error) {
		st["seen"] = url + " " + params["id"]
		return st, nil
	}
	item.Topics = func(st map[string]any) []string { return []string{"item"} }
	bs["Item"] = item
	f := hosttest.NewFake(bs)
	engineEnd, _ := pair(t, nil, Serve(f))
	ctx := context.Background()
	req := host.UpdateRequest{Component: "Item", Session: "s1", State: map[string]any{"id": 6.0}, URL: "/items/6", Params: map[string]string{"id": "6"}}

	res, err := Bridge{C: engineEnd, Caps: Caps{Update: true, Resubscribe: true}}.Update(ctx, req)
	if err != nil || !reflect.DeepEqual(res, host.StateResult{State: map[string]any{"id": 6.0, "seen": "/items/6 6"}, Subscribe: []string{"item"}}) {
		t.Fatalf("update: %+v %v", res, err)
	}
	if c := f.CallsOf("update"); len(c) != 1 || !reflect.DeepEqual(c[0].Params, req.Params) || c[0].URL != "/items/6" || c[0].Session != "s1" {
		t.Fatalf("update call: %+v", c)
	}
	res, err = Bridge{C: engineEnd, Caps: Caps{Update: true}}.Update(ctx, req)
	if err != nil || res.Subscribe != nil {
		t.Fatalf("update without resubscribe: %+v %v", res, err)
	}

	v0End, _ := pair(t, nil, Serve(hosttest.WithoutUpdate(f)))
	var he *host.Error
	if _, err := (Bridge{C: v0End}).Update(ctx, req); !errors.As(err, &he) || he.Code != "unknown_method" {
		t.Fatalf("update of a v0 host: %#v", err)
	}
}
