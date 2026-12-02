package hostengine

import (
	"bufio"
	"context"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// openStream loads the page at path and opens its live connection over the
// event-stream fallback (the transport a browser takes after failing to open
// a socket), returning once the stream's ready event arrived. The stream is
// left open: the browser holding it.
func openStream(t *testing.T, base, path string) {
	t.Helper()
	code, html := get(t, base+path)
	m := tokenRe.FindStringSubmatch(html)
	if code != 200 || m == nil {
		t.Fatalf("%s: %d, not a live page: %s", path, code, html)
	}
	req, _ := http.NewRequest("GET", base+"/_vuka/live?transport=sse&t="+m[1], nil)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 {
		t.Fatalf("stream: %d", res.StatusCode)
	}
	br := bufio.NewReader(res.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		if strings.HasPrefix(line, "event: ready") {
			return
		}
	}
}

// stopWithin sends stop and asserts its reply arrives and Run returns nil,
// both within limit.
func stopWithin(t *testing.T, hc interface {
	Call(context.Context, string, any, any) error
}, done chan error, limit time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if err := hc.Call(ctx, "stop", nil, nil); err != nil {
		t.Fatalf("stop after %v: %v", time.Since(start), err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(limit - time.Since(start)):
		t.Fatalf("the engine didn't exit within %v", limit)
	}
	return time.Since(start)
}

// A page live over the event-stream fallback is a request in flight, which
// the server's Shutdown waits for: the engine closes the live pages as the
// shutdown starts, so the stream ends at once, its instance unmounts, and
// stop is answered well inside the deadline.
func TestEngineStopEndsEventStreams(t *testing.T) {
	h := newTestHost(t)
	base, hc, done := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	openStream(t, base, "/")
	waitFor(t, "the stream's mount", func() bool { return len(h.CallsOf("mount")) == 1 })
	if took := stopWithin(t, hc, done, 3*time.Second); took > time.Second {
		t.Fatalf("stop took %v with a live event stream open", took)
	}
	if n := len(h.CallsOf("unmount")); n != 1 {
		t.Fatalf("unmounts: %d", n)
	}
}

// A connection no request was sent on yet (a browser's preconnect) counts
// as busy for Shutdown's first 5s: the engine closes it as the shutdown
// starts.
func TestEngineStopClosesUnusedConns(t *testing.T) {
	h := newTestHost(t)
	base, hc, done := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(20 * time.Millisecond) // accepted
	if took := stopWithin(t, hc, done, 3*time.Second); took > time.Second {
		t.Fatalf("stop took %v with an unused connection open", took)
	}
}

// A drain held past the deadline — a live page whose browser never answers
// the close handshake, and a page request waiting on a host's mount that
// doesn't come — is a degraded stop: one line names what was still
// draining, it is closed, stop is still answered and Run returns nil, all
// shortly after the deadline.
func TestEngineStopDeadline(t *testing.T) {
	bs := hosttest.Behaviors()
	counter := bs["Counter"]
	var hold atomic.Bool
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	mount := counter.Mount
	counter.Mount = func(st map[string]any, url string) (map[string]any, []string, error) {
		if hold.Load() {
			<-release
		}
		return mount(st, url)
	}
	bs["Counter"] = counter
	h := newTestHostOf(t, bs)
	var out syncBuf
	cfg := Config{Manifest: manifestFile(t), ShutdownTimeout: 300 * time.Millisecond, Log: log.New(&out, "", 0)}
	base, hc, done := startEngine(t, h, cfg, nil)
	join(t, base, "/") // never read again: its close handshake goes unanswered
	hold.Store(true)
	go http.Get(base + "/") // waits on the host's mount
	waitFor(t, "the held request", func() bool { return len(h.CallsOf("mount")) == 2 })
	took := stopWithin(t, hc, done, 3*time.Second)
	if took < 300*time.Millisecond || took > 2*time.Second {
		t.Fatalf("stop took %v, the deadline being 300ms", took)
	}
	line := ""
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "shutdown deadline") {
			if line != "" {
				t.Fatalf("two deadline lines:\n%s", out.String())
			}
			line = l
		}
	}
	for _, want := range []string{"(300ms)", "http_requests=1 [GET / ", "live_sockets=1", "live_joined=1", "unmounts_pending=1 [Counter]"} {
		if !strings.Contains(line, want) {
			t.Errorf("the deadline line lacks %q: %s", want, line)
		}
	}
	// the page it closed unmounted before stop's reply
	waitFor(t, "the unmount", func() bool { return len(h.CallsOf("unmount")) == 1 })
	if strings.Contains(out.String(), "context deadline exceeded") {
		t.Errorf("the bare context error logged:\n%s", out.String())
	}
}
