package hostengine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// sHost is a host streaming its responses and answering raw prefixes, as
// a host SDK does: over real unix sockets, from one or several
// connections ("processes"), each answering the calls it is given and
// sending its streams' chunks over itself, at most host.StreamWindow of a
// stream unanswered. The engine's stream_cancel stops the producer.
type sHost struct {
	fake *hosttest.Fake
	sock string
	caps []string
	man  json.RawMessage

	onRequest func(idx int, req host.Request) (host.Response, producer)
	onRaw     func(idx int, c *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer)
	rawErr    func(req host.RawRequest) error

	mu       sync.Mutex
	conns    []*hostproto.Conn
	cancels  map[string]context.CancelFunc
	canceled map[string]int // req → the connection the cancel came on
	first    chan *hostproto.Conn
}

// producer sends a stream's chunks once the begin is written: next gives
// each chunk's data, false after the last.
type producer func(ctx context.Context) (data []byte, more bool, err error)

func newSHost(t *testing.T, man json.RawMessage, caps ...string) *sHost {
	t.Helper()
	dir, err := os.MkdirTemp("", "vks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &sHost{fake: hosttest.NewFake(hosttest.Behaviors()), sock: filepath.Join(dir, "host.sock"), caps: caps, man: man,
		cancels: map[string]context.CancelFunc{}, canceled: map[string]int{}, first: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			h.mu.Lock()
			idx := len(h.conns)
			var pc *hostproto.Conn
			serve := hostproto.Serve(h.fake)
			pc = hostproto.New(c, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
				return h.handle(ctx, idx, pc, serve, method, params)
			})
			h.conns = append(h.conns, pc)
			h.mu.Unlock()
			t.Cleanup(func() { pc.Close() })
			if idx == 0 {
				h.first <- pc
				continue
			}
			go pc.Call(context.Background(), "ready", h.readyParams(), nil)
		}
	}()
	return h
}

func (h *sHost) readyParams() map[string]any {
	return map[string]any{"manifest": h.man, "caps": h.caps}
}

func (h *sHost) conn(i int) *hostproto.Conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[i]
}

func (h *sHost) cancelOf(req string) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	idx, ok := h.canceled[req]
	return idx, ok
}

func (h *sHost) handle(ctx context.Context, idx int, pc *hostproto.Conn, serve hostproto.Handler, method string, params json.RawMessage) (any, error) {
	switch method {
	case "request":
		var req host.Request
		json.Unmarshal(params, &req)
		if h.onRequest == nil {
			return serve(ctx, method, params)
		}
		res, p := h.onRequest(idx, req)
		if !res.Stream {
			return res, nil
		}
		return hostproto.AfterWrite(res, func() { go h.pump(pc, req.Req, p) }), nil
	case "request_raw":
		var req host.RawRequest
		json.Unmarshal(params, &req)
		if h.rawErr != nil {
			if err := h.rawErr(req); err != nil {
				return nil, err
			}
		}
		res, p := h.onRaw(idx, pc, req)
		if !res.Stream {
			return res, nil
		}
		return hostproto.AfterWrite(res, func() { go h.pump(pc, req.Req, p) }), nil
	case "stream_cancel":
		var c host.StreamCancel
		json.Unmarshal(params, &c)
		h.mu.Lock()
		h.canceled[c.Req] = idx
		if cancel := h.cancels[c.Req]; cancel != nil {
			cancel()
		}
		h.mu.Unlock()
		return nil, nil
	}
	return serve(ctx, method, params)
}

// pump sends a stream's chunks: within the window, in its own
// goroutines (so they may reach the engine out of order), stopping at a
// cancel or a chunk's error.
func (h *sHost) pump(pc *hostproto.Conn, req string, p producer) {
	ctx, cancel := context.WithCancel(context.Background())
	h.mu.Lock()
	h.cancels[req] = cancel
	h.mu.Unlock()
	defer cancel()
	window := make(chan struct{}, host.StreamWindow)
	var failed atomic.Bool
	var wg sync.WaitGroup
	for seq := int64(0); ; seq++ {
		data, more, err := p(ctx)
		c := host.BodyChunk{Req: req, Seq: seq, Data: base64.StdEncoding.EncodeToString(data), End: !more}
		if err != nil {
			c.End, c.Error = true, &host.Error{Code: "internal", Message: err.Error()}
		}
		select {
		case window <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		if failed.Load() || ctx.Err() != nil {
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := pc.Call(context.Background(), "body_chunk", c, nil); err != nil {
				failed.Store(true)
				cancel()
			}
			<-window
		}()
		if c.End {
			wg.Wait()
			return
		}
	}
}

// streamManifest is the test app with endpoints, raw prefixes and api
// prefixes added.
func streamManifest(t *testing.T, extra map[string]any) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func startSEngine(t *testing.T, h *sHost, cfg Config) string {
	t.Helper()
	cfg.HostSock = h.sock
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.Log == nil {
		cfg.Log = log.New(io.Discard, "", 0)
	}
	done, ended := make(chan error, 1), make(chan struct{})
	go func() { done <- Run(context.Background(), cfg); close(ended) }()
	var pc *hostproto.Conn
	select {
	case pc = <-h.first:
	case err := <-done:
		t.Fatalf("the engine ended: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the engine never connected")
	}
	var res readyResult
	if err := pc.Call(context.Background(), "ready", h.readyParams(), &res); err != nil {
		t.Fatalf("ready: %v", err)
	}
	t.Cleanup(func() {
		pc.Close()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			t.Error("the engine didn't end with its socket")
		}
	})
	return "http://" + res.Addr
}

// chunks is a producer of n chunks of size bytes each, every byte b.
func chunks(n, size int, b byte) producer {
	data := bytes.Repeat([]byte{b}, size)
	i := 0
	return func(context.Context) ([]byte, bool, error) {
		i++
		if i > n {
			return nil, false, nil
		}
		return data, true, nil
	}
}

// texts is a producer of the texts, in order.
func texts(ts ...string) producer {
	i := 0
	return func(context.Context) ([]byte, bool, error) {
		if i == len(ts) {
			return nil, false, nil
		}
		i++
		return []byte(ts[i-1]), true, nil
	}
}

var epStreams = []any{
	map[string]any{"method": "GET", "path": "/big"},
	map[string]any{"method": "GET", "path": "/forever"},
	map[string]any{"method": "GET", "path": "/events"},
	map[string]any{"method": "GET", "path": "/csv", "cache": map[string]any{"ttl": 60}},
}

// A 100 MiB download through the engine with its memory flat: the
// engine holds a window of the stream (4 chunks of 1 MiB) whatever its
// size. The heap is sampled through the transfer; the process's peak
// resident size is checked too.
func TestStreamDownloadFlatMemory(t *testing.T) {
	if raceEnabled {
		// 100 MiB under the race detector takes the CPU from the suites
		// running beside it (Chrome's time out); the store runs, without
		// it, measure the transfer
		t.Skip("measured without the race detector")
	}
	const total = 100
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		return host.Response{Headers: map[string]string{"Content-Type": "application/octet-stream", "Content-Length": fmt.Sprint(total << 20)}, Stream: true},
			chunks(total, 1<<20, 'x')
	}
	base := startSEngine(t, h, Config{})

	defer debug.SetGCPercent(debug.SetGCPercent(25))
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	rssBefore := maxRSS()
	var peak atomic.Uint64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse > peak.Load() {
				peak.Store(ms.HeapInuse)
			}
		}
	}()
	res, err := http.Get(base + "/big")
	if err != nil {
		t.Fatal(err)
	}
	if res.ContentLength != total<<20 {
		t.Fatalf("Content-Length %d", res.ContentLength)
	}
	sum := sha256.New()
	n, err := io.Copy(sum, res.Body)
	res.Body.Close()
	close(stop)
	<-sampled
	if err != nil || n != total<<20 {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	want := sha256.New()
	for range total {
		want.Write(bytes.Repeat([]byte{'x'}, 1<<20))
	}
	if !bytes.Equal(sum.Sum(nil), want.Sum(nil)) {
		t.Fatal("the body isn't the chunks in order")
	}
	grew := int64(peak.Load()) - int64(before.HeapInuse)
	rssGrew := maxRSS() - rssBefore
	t.Logf("100 MiB streamed: heap in use grew at most %.1f MiB, peak RSS grew %.1f MiB", float64(grew)/(1<<20), float64(rssGrew)/(1<<20))
	if grew > 32<<20 {
		t.Fatalf("the heap grew %d MiB for a 100 MiB stream: the body was buffered", grew>>20)
	}
	if rssGrew > 64<<20 {
		t.Fatalf("the peak RSS grew %d MiB for a 100 MiB stream", rssGrew>>20)
	}
}

// The client going away cancels the host's producer at once, even while
// it waits on something of its own between chunks: stream_cancel on the
// connection that answered the call; a chunk after it is gone.
func TestStreamCancelOnDisconnect(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	stopped := make(chan string, 1)
	var reqID atomic.Value
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		reqID.Store(req.Req)
		i := 0
		return host.Response{Headers: map[string]string{"Content-Type": "text/plain"}, Stream: true}, func(ctx context.Context) ([]byte, bool, error) {
			i++
			if i == 1 {
				return []byte("first\n"), true, nil
			}
			select { // waits on its source: only the cancel stops it
			case <-ctx.Done():
				stopped <- "canceled"
				return nil, true, nil
			case <-time.After(time.Minute):
				stopped <- "not canceled"
				return []byte("late\n"), true, nil
			}
		}
	}
	base := startSEngine(t, h, Config{})
	res, err := http.Get(base + "/forever")
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if err != nil || line != "first\n" {
		t.Fatalf("first line %q: %v", line, err)
	}
	gone := time.Now()
	res.Body.Close() // the client goes away
	select {
	case s := <-stopped:
		if s != "canceled" {
			t.Fatal(s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the producer wasn't canceled")
	}
	t.Logf("canceled %s after the client went away", time.Since(gone).Round(time.Millisecond))
	if time.Since(gone) > 2*time.Second {
		t.Fatalf("canceled after %s", time.Since(gone))
	}
	if idx, ok := h.cancelOf(reqID.Load().(string)); !ok || idx != 0 {
		t.Fatalf("stream_cancel: on %d %v", idx, ok)
	}
	err = h.conn(0).Call(context.Background(), "body_chunk", host.BodyChunk{Req: reqID.Load().(string), Seq: 1, Data: base64.StdEncoding.EncodeToString([]byte("x"))}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "gone" {
		t.Fatalf("a chunk after the cancel: %v", err)
	}
}

// An event stream delivers each event as the host yields it — the next
// isn't produced until the client read the one before — with an event
// stream's headers, uncompressed, and the engine's heartbeat in the quiet.
// With metrics on, the requests' recording writer flushes it as the
// engine's own does (observe.go).
func TestStreamSSE(t *testing.T) {
	t.Run("plain", func(t *testing.T) { testStreamSSE(t, Config{}) })
	t.Run("metrics", func(t *testing.T) { testStreamSSE(t, Config{Metrics: "/metrics"}) })
}

func testStreamSSE(t *testing.T, cfg Config) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	read := make(chan string)
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		i := 0
		return host.Response{Headers: map[string]string{"Content-Type": "text/event-stream"}, Stream: true, Heartbeat: 1}, func(ctx context.Context) ([]byte, bool, error) {
			i++
			if i > 1 {
				select { // the client read the event before: delivered as yielded
				case <-read:
				case <-ctx.Done():
					return nil, false, nil
				}
			}
			if i > 3 {
				return nil, false, nil
			}
			return []byte(fmt.Sprintf("data: event %d\n\n", i)), true, nil
		}
	}
	base := startSEngine(t, h, cfg)
	req, _ := http.NewRequest("GET", base+"/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct, cc, xa, ce := res.Header.Get("Content-Type"), res.Header.Get("Cache-Control"), res.Header.Get("X-Accel-Buffering"), res.Header.Get("Content-Encoding"); ct != "text/event-stream" || cc != "no-cache" || xa != "no" || ce != "" {
		t.Fatalf("headers: %q %q %q %q", ct, cc, xa, ce)
	}
	br := bufio.NewReader(res.Body)
	event := func() string {
		var b strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("reading: %v (%q)", err, b.String())
			}
			if line == "\n" {
				return b.String()
			}
			b.WriteString(line)
		}
	}
	for i := 1; i <= 3; i++ {
		ev := event()
		if i == 2 {
			// a second of quiet: the heartbeat comes first
			if ev != ":\n" {
				t.Fatalf("no heartbeat before event 2: %q", ev)
			}
			ev = event()
		}
		if want := fmt.Sprintf("data: event %d\n", i); ev != want {
			t.Fatalf("event %d: %q", i, ev)
		}
		if i == 1 {
			time.Sleep(1200 * time.Millisecond)
		}
		read <- ev
	}
	if rest, err := io.ReadAll(br); err != nil || len(rest) != 0 {
		t.Fatalf("after the last event: %q %v", rest, err)
	}
}

// A slow client suspends a fast producer: with the client not reading,
// the host's producer stops once the window and the socket buffers are
// full; it resumes when the client reads, and the body is whole.
func TestStreamBackpressure(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	var produced atomic.Int64
	const n, size = 2000, 64 << 10 // 125 MiB if nothing held it back
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		p := chunks(n, size, 'b')
		return host.Response{Headers: map[string]string{"Content-Type": "application/octet-stream"}, Stream: true}, func(ctx context.Context) ([]byte, bool, error) {
			d, more, err := p(ctx)
			if more {
				produced.Add(1)
			}
			return d, more, err
		}
	}
	base := startSEngine(t, h, Config{})
	res, err := http.Get(base + "/big")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// the producer fills the window and the socket buffers, then holds: wait
	// for it to stop, however slowly a loaded machine gets there, then see
	// that it stays stopped
	a, deadline := produced.Load(), time.Now().Add(30*time.Second)
	for still := 0; still < 5; {
		time.Sleep(100 * time.Millisecond)
		if now := produced.Load(); now != a {
			a, still = now, 0
		} else {
			still++
		}
		if time.Now().After(deadline) {
			t.Fatalf("the producer ran on while the client read nothing: %d of %d chunks and counting", a, n)
		}
	}
	time.Sleep(500 * time.Millisecond)
	b := produced.Load()
	t.Logf("not reading: %d chunks (%.1f MiB) produced, then %d", a, float64(a*size)/(1<<20), b)
	if a != b {
		t.Fatalf("the producer ran on while the client read nothing: %d then %d chunks", a, b)
	}
	if a >= n/2 {
		t.Fatalf("%d of %d chunks produced with the client reading nothing", a, n)
	}
	got, err := io.Copy(io.Discard, res.Body)
	if err != nil || got != n*size || produced.Load() != n {
		t.Fatalf("read %d bytes (%v), produced %d", got, err, produced.Load())
	}
}

// Chunks reaching the engine out of order apply in seq order; a chunk
// past the window is refused and aborts the stream; a declared
// Content-Length the stream misses aborts it; a stream ending in an
// error aborts it; trailers go out with the end.
func TestStreamProtocolEdges(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	type answer struct {
		res host.Response
		p   producer
	}
	next := make(chan answer, 1)
	reqs := make(chan string, 1)
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		a := <-next
		if a.p == nil {
			reqs <- req.Req
			return a.res, func(ctx context.Context) ([]byte, bool, error) { <-ctx.Done(); return nil, false, nil }
		}
		return a.res, a.p
	}
	base := startSEngine(t, h, Config{})
	begin := host.Response{Headers: map[string]string{"Content-Type": "text/plain"}, Stream: true}

	// out of order, by hand: seq 2, 1, then 0, then the end
	next <- answer{res: begin}
	got := make(chan string, 1)
	go func() {
		res, err := http.Get(base + "/csv")
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(res.Body)
		got <- string(b) + "|" + res.Trailer.Get("X-Rows")
	}()
	req := <-reqs
	c := h.conn(0)
	var wg sync.WaitGroup
	for _, seq := range []int64{2, 1, 0} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Call(context.Background(), "body_chunk", host.BodyChunk{Req: req, Seq: seq, Data: base64.StdEncoding.EncodeToString([]byte(fmt.Sprint(seq)))}, nil)
		}()
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	if err := c.Call(context.Background(), "body_chunk", host.BodyChunk{Req: req, Seq: 3, End: true, Trailers: map[string]string{"X-Rows": "3"}}, nil); err != nil {
		t.Fatal(err)
	}
	if s := <-got; s != "012|3" {
		t.Fatalf("out of order: %q", s)
	}

	// past the window: the stream is aborted
	next <- answer{res: begin}
	go func() {
		res, err := http.Get(base + "/csv")
		if err != nil {
			got <- "error"
			return
		}
		_, err = io.ReadAll(res.Body)
		got <- fmt.Sprint(err)
	}()
	req = <-reqs
	err := c.Call(context.Background(), "body_chunk", host.BodyChunk{Req: req, Seq: host.StreamWindow}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "window" {
		t.Fatalf("past the window: %v", err)
	}
	if s := <-got; !strings.Contains(s, "unexpected EOF") {
		t.Fatalf("an aborted stream reads as %q", s)
	}

	// a stream ending in an error, and one short of its length, are aborted
	for _, a := range []answer{
		{begin, func() producer {
			i := 0
			return func(context.Context) ([]byte, bool, error) {
				i++
				if i == 1 {
					return []byte("half"), true, nil
				}
				return nil, false, errors.New("the source failed")
			}
		}()},
		{host.Response{Headers: map[string]string{"Content-Length": "10"}, Stream: true}, texts("short")},
	} {
		next <- a
		res, err := http.Get(base + "/csv")
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err == nil {
			t.Fatalf("a failed stream ended cleanly: %q", b)
		}
	}

	// a cached endpoint's streamed response isn't kept
	for range 2 {
		next <- answer{res: begin, p: texts("fresh")}
		if code, body := get(t, base+"/csv"); code != 200 || body != "fresh" {
			t.Fatalf("%d %q", code, body)
		}
	}
}

// What an endpoint's stream may not be: without the cap, a heartbeat
// outside an event stream, a stream with 204, a header off the
// allowlist — each a 500, the host's producer canceled.
func TestStreamRefusals(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	var res atomic.Pointer[host.Response]
	var reqs atomic.Value
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		reqs.Store(req.Req)
		return *res.Load(), texts("x")
	}
	base := startSEngine(t, h, Config{})
	for name, r := range map[string]host.Response{
		"heartbeat":  {Stream: true, Heartbeat: 5, Headers: map[string]string{"Content-Type": "text/plain"}},
		"204":        {Status: 204, Stream: true},
		"a header":   {Stream: true, Headers: map[string]string{"X-Other": "1"}},
		"both":       {Stream: true, Body: strBody(host.BodyText, "x")},
		"heartbeats": {Stream: true, Heartbeat: 99999, Headers: map[string]string{"Content-Type": "text/event-stream"}},
	} {
		res.Store(&r)
		if code, _ := get(t, base+"/csv"); code != 500 {
			t.Fatalf("%s: %d", name, code)
		}
		req := reqs.Load().(string)
		waitFor(t, name+"'s cancel", func() bool { _, ok := h.cancelOf(req); return ok })
	}

	// a host without the cap gets no req, and a stream from it is refused
	h2 := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints")
	var sawReq atomic.Bool
	h2.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		sawReq.Store(req.Req != "")
		return host.Response{Stream: true}, texts("x")
	}
	base2 := startSEngine(t, h2, Config{})
	if code, _ := get(t, base2+"/csv"); code != 500 || sawReq.Load() {
		t.Fatalf("without the cap: %d, req given %v", code, sawReq.Load())
	}
}

// Live pages keep their events flowing while streams are open: the same
// visitor's page and another's answer at once beside an event stream
// that never ends, on the one host connection the stream uses.
func TestStreamLiveEventsFlow(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream", "update")
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		return host.Response{Headers: map[string]string{"Content-Type": "text/event-stream"}, Stream: true}, func(ctx context.Context) ([]byte, bool, error) {
			select {
			case <-ctx.Done():
				return nil, false, nil
			case <-time.After(5 * time.Millisecond):
				return []byte("data: tick\n\n"), true, nil
			}
		}
	}
	base := startSEngine(t, h, Config{})
	jar := newJar()
	client := &http.Client{Jar: jar}
	var open []*http.Response
	for range 3 {
		res, err := client.Get(base + "/events")
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, res)
		go io.Copy(io.Discard, res.Body)
	}
	defer func() {
		for _, r := range open {
			r.Body.Close()
		}
	}()
	for _, who := range []string{"same", "other"} {
		ws, html := join(t, base, "/")
		id := instanceID(t, html)
		for i := 1; i <= 20; i++ {
			start := time.Now()
			send(t, ws, map[string]any{"type": "event", "ref": i + 1, "target": id + ":Inc", "event": "click"})
			m := must(t, ws)
			if m.Type != live.PatchMsg || m.Error != "" || !strings.Contains(m.Updates[0].HTML, fmt.Sprintf(`<p class="count">%d</p>`, i)) {
				t.Fatalf("%s: event %d: %+v", who, i, m)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("%s: event %d took %s beside the streams", who, i, d)
			}
		}
	}
}

// Several host processes: each stream's chunks come over the connection
// that answered its call, its cancel goes back to it, and streams on
// different connections run side by side.
func TestStreamProcesses(t *testing.T) {
	h := newSHost(t, streamManifest(t, map[string]any{"endpoints": epStreams}), "endpoints", "stream")
	var byConn sync.Map // req → the connection that answered
	h.onRequest = func(idx int, req host.Request) (host.Response, producer) {
		byConn.Store(req.Req, idx)
		time.Sleep(50 * time.Millisecond) // the calls overlap: the pool spreads them
		i := 0
		return host.Response{Headers: map[string]string{"Content-Type": "text/plain"}, Stream: true}, func(ctx context.Context) ([]byte, bool, error) {
			i++
			if i <= 3 {
				return []byte(fmt.Sprintf("%d from %d\n", i, idx)), true, nil
			}
			<-ctx.Done()
			return nil, false, nil
		}
	}
	base := startSEngine(t, h, Config{})
	if err := h.conn(0).Call(context.Background(), "processes", map[string]any{"count": 3, "concurrency": 1}, nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "three connections", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.conns) == 3 })
	time.Sleep(100 * time.Millisecond) // their ready answered
	bodies := make([]*http.Response, 6)
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := http.Get(base + "/forever")
			if err != nil {
				t.Error(err)
				return
			}
			bodies[i] = res
		}()
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	// six open streams take no call slot: with a concurrency of 1 on
	// each of three processes, a page still loads at once
	start := time.Now()
	if code, _ := get(t, base+"/"); code != 200 || time.Since(start) > 2*time.Second {
		t.Fatalf("a page beside six streams: %d after %s", code, time.Since(start))
	}
	conns := map[int]bool{}
	for _, res := range bodies {
		br := bufio.NewReader(res.Body)
		var idx int
		for i := 1; i <= 3; i++ {
			line, err := br.ReadString('\n')
			var n int
			if _, serr := fmt.Sscanf(line, "%d from %d", &n, &idx); err != nil || serr != nil || n != i {
				t.Fatalf("line %d: %q %v", i, line, err)
			}
		}
		conns[idx] = true
		res.Body.Close()
	}
	if len(conns) < 2 {
		t.Fatalf("six streams with a concurrency of 1 all on %v", conns)
	}
	byConn.Range(func(k, v any) bool {
		req, idx := k.(string), v.(int)
		waitFor(t, "the cancel of "+req, func() bool { _, ok := h.cancelOf(req); return ok })
		if got, _ := h.cancelOf(req); got != idx {
			t.Fatalf("%s: answered on %d, canceled on %d", req, idx, got)
		}
		return true
	})
}

func newJar() http.CookieJar {
	j, _ := cookiejar.New(nil)
	return j
}
