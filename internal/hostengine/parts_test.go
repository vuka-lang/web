package hostengine

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2"
)

// slowHost answers the call a part runs after a delay.
type slowHost struct {
	*hosttest.Fake
	delay time.Duration
	fail  bool
}

func (s slowHost) Call(ctx context.Context, req host.CallRequest) (host.CallResult, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return host.CallResult{}, ctx.Err()
	}
	if s.fail {
		return host.CallResult{}, context.DeadlineExceeded
	}
	return host.CallResult{Value: map[string]any{"Open": 7}}, nil
}

func partsManifest() json.RawMessage {
	m := map[string]any{
		"v": 0, "name": "reports",
		"routes": []any{map[string]any{"path": "/report", "component": "Report"}},
		"components": []any{map[string]any{
			"name": "Report", "live": false,
			"ir": map[string]any{"s": []string{"<h1>Report</h1>", ""}, "d": []any{map[string]any{
				"t": "part", "method": "Stats", "as": "stats",
				"then":     map[string]any{"s": []string{"<p>", " open</p>"}, "d": []any{map[string]any{"t": "v", "p": []string{"stats", "Open"}, "esc": "text"}}},
				"fallback": map[string]any{"s": []string{"<i>loading</i>"}, "d": []any{}},
				"error":    map[string]any{"s": []string{"<b>unavailable</b>"}, "d": []any{}},
			}}},
			"state": map[string]any{}, "events": []string{},
		}},
	}
	b, _ := json.Marshal(m)
	return b
}

func startParts(t *testing.T, delay time.Duration, fail bool) string {
	t.Helper()
	web.PartsInTests(true)
	t.Cleanup(func() { web.PartsInTests(false) })
	h := newTestHostOf(t, map[string]hosttest.Behavior{"Report": {}})
	var sb host.HostBridge = slowHost{Fake: h.Fake, delay: delay, fail: fail}
	h.serve.Store(&sb)
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": partsManifest(), "caps": []string{"call"}})
	return base
}

// A document load gets the page with the part's fallback at once, and the
// part in the same response as its method returns.
func TestPartStreamsIntoTheFirstResponse(t *testing.T) {
	base := startParts(t, 400*time.Millisecond, false)
	req, _ := http.NewRequest("GET", base+"/report", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var fallbackAt, valueAt time.Duration
	var all strings.Builder
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
	sc.Split(bufio.ScanBytes)
	for sc.Scan() {
		all.Write(sc.Bytes())
		s := all.String()
		if fallbackAt == 0 && strings.Contains(s, "<i>loading</i>") {
			fallbackAt = time.Since(start)
		}
		if valueAt == 0 && strings.Contains(s, "<p>7 open</p>") {
			valueAt = time.Since(start)
		}
	}
	if fallbackAt == 0 || valueAt == 0 {
		t.Fatalf("fallback at %v, value at %v:\n%s", fallbackAt, valueAt, all.String())
	}
	if valueAt-fallbackAt < 200*time.Millisecond {
		t.Fatalf("the fallback must arrive before the method returns: fallback %v, value %v", fallbackAt, valueAt)
	}
	// a document with parts carries the runtime for its parts, but joins no
	// socket: no token
	if strings.Contains(all.String(), "data-vk-token") {
		t.Fatalf("a document with a part joins no socket:\n%s", all.String())
	}
}

// A failing method shows the part's error tree; the rest of the page is the
// same.
func TestPartErrorShowsItsErrorTree(t *testing.T) {
	base := startParts(t, 0, true)
	req, _ := http.NewRequest("GET", base+"/report", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := res.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if s := b.String(); !strings.Contains(s, "<h1>Report</h1>") || !strings.Contains(s, "<b>unavailable</b>") {
		t.Fatalf("%s", s)
	}
}

// A fetch of the page (not a document load) is sent whole, the part's
// fallback in place, without waiting for the method.
func TestPartIsAskedForAfterAFetch(t *testing.T) {
	base := startParts(t, 600*time.Millisecond, false)
	start := time.Now()
	res, err := http.Get(base + "/report")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := res.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if took := time.Since(start); took > 400*time.Millisecond {
		t.Fatalf("the page waited for its part: %v", took)
	}
	if s := b.String(); !strings.Contains(s, "<i>loading</i>") || strings.Contains(s, "7 open") {
		t.Fatalf("%s", s)
	}
}
