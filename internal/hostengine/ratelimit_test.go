package hostengine

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/store"
)

// limitManifest is the test app's manifest with limits: the counter's
// route counting its events, an endpoint with a limit of its own, two
// under a limited API prefix, and one open.
func limitManifest(t *testing.T) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["routes"].([]any)[0].(map[string]any)["limit"] = map[string]any{"rate": 3, "per": "1h", "events": true}
	m["endpoints"] = []any{
		map[string]any{"method": "GET", "path": "/scarce", "limit": map[string]any{"rate": 1, "per": "1h", "burst": 1}},
		map[string]any{"method": "GET", "path": "/open"},
		map[string]any{"method": "GET", "path": "/api/a"},
		map[string]any{"method": "GET", "path": "/api/b"},
	}
	m["api"] = []any{map[string]any{"prefix": "/api/", "limit": map[string]any{"rate": 2, "per": "1h"}}}
	b, _ := json.Marshal(m)
	return b
}

// Manifest limits end to end: the engine admits a limit's cap per window
// and refuses the rest with 429, Retry-After and the message, without
// calling the host; an API prefix is one budget; a route's limit counts
// its renders and, with events, its live events.
func TestLimitsEndToEnd(t *testing.T) {
	var calls atomic.Int64
	answer := func(req host.Request) (host.Response, error) {
		calls.Add(1)
		return host.Response{Body: jsonBody("ok")}, nil
	}
	h, _ := newEndpointHost(t, answer)
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": limitManifest(t), "caps": []string{"endpoints", "session"}})

	// the endpoint's own limit: rate 1 + burst 1 admits two of the window
	for i, want := range []int{200, 200, 429, 429} {
		res, body := do(t, "GET", base+"/scarce", "", nil)
		if res.StatusCode != want {
			t.Fatalf("GET /scarce #%d: %d, want %d (%s)", i+1, res.StatusCode, want, body)
		}
		if want == 429 && (res.Header.Get("Retry-After") == "" || !strings.Contains(body, "too many requests")) {
			t.Fatalf("GET /scarce #%d: Retry-After %q, %s", i+1, res.Header.Get("Retry-After"), body)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("the host served %d request calls, want 2: a refused request never reaches it", n)
	}

	// an endpoint without a limit stays open (no app-wide default here)
	for range 4 {
		if res, _ := do(t, "GET", base+"/open", "", nil); res.StatusCode != 200 {
			t.Fatalf("GET /open: %d", res.StatusCode)
		}
	}

	// the API prefix is one budget for the endpoints under it
	for i, tc := range []struct {
		path string
		want int
	}{{"/api/a", 200}, {"/api/b", 200}, {"/api/a", 429}} {
		if res, _ := do(t, "GET", base+tc.path, "", nil); res.StatusCode != tc.want {
			t.Fatalf("#%d GET %s: %d, want %d", i+1, tc.path, res.StatusCode, tc.want)
		}
	}

	// the counter's route: the render and two events spend rate 3; the
	// next event is an error reply, the host not called for it, and the
	// page keeps serving its socket
	ws, html := join(t, base, "/")
	id := instanceID(t, html)
	h.Reset()
	for i, wantErr := range []bool{false, false, true, true} {
		send(t, ws, map[string]any{"type": "event", "ref": i + 2, "target": id + ":Inc", "event": "click"})
		m := must(t, ws)
		if (m.Error != "") != wantErr {
			t.Fatalf("event #%d: error %q, want an error %v", i+1, m.Error, wantErr)
		}
		if wantErr && !strings.Contains(m.Error, "too many requests") {
			t.Fatalf("event #%d: error %q", i+1, m.Error)
		}
	}
	if n := len(h.CallsOf("event")); n != 2 {
		t.Fatalf("the host served %d events, want 2", n)
	}
	// the route's renders share the budget: spent now
	if code, _ := get(t, base+"/"); code != 429 {
		t.Fatalf("GET / after the budget: %d, want 429", code)
	}
	// another route keeps its own (here: none)
	if code, _ := get(t, base+"/feed/a"); code != 200 {
		t.Fatalf("GET /feed/a: %d", code)
	}
}

// The window arithmetic on a fake clock: a window admits its cap, the
// wait runs to the window's end, counters are per scope and client, and
// a fresh window admits again.
func TestLimitWindowTurns(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	clock := func() time.Time { return now }
	l := newLimits(store.NewMemory(clock), nil, nil)
	l.now = clock
	lim := &host.Limit{Rate: 2, Per: "1m"}
	ctx := context.Background()
	for i := range 2 {
		if w := l.take(ctx, "p:/x", "i:1.2.3.4", lim); w != 0 {
			t.Fatalf("#%d: %v", i+1, w)
		}
	}
	w := l.take(ctx, "p:/x", "i:1.2.3.4", lim)
	if w <= 0 || w > time.Minute {
		t.Fatalf("over the cap: %v, want a wait within the window", w)
	}
	end := time.UnixMilli((now.UnixMilli()/60000 + 1) * 60000)
	if got := now.Add(w); !got.Equal(end) {
		t.Fatalf("the wait runs to %v, want the window's end %v", got, end)
	}
	if w := l.take(ctx, "p:/x", "i:5.6.7.8", lim); w != 0 {
		t.Fatalf("another client: %v", w)
	}
	if w := l.take(ctx, "e:GET /x", "i:1.2.3.4", lim); w != 0 {
		t.Fatalf("another scope: %v", w)
	}
	now = now.Add(2 * time.Minute)
	if w := l.take(ctx, "p:/x", "i:1.2.3.4", lim); w != 0 {
		t.Fatalf("a fresh window: %v", w)
	}
	// a store that fails admits, logged — as the login throttle does
	logged := 0
	l2 := newLimits(failingStore{}, nil, func(string, ...any) { logged++ })
	l2.now = clock
	if w := l2.take(ctx, "p:/x", "i:1.2.3.4", &host.Limit{Rate: 1}); w != 0 || logged != 1 {
		t.Fatalf("a failing store: wait %v, logged %d", w, logged)
	}
}

type failingStore struct{ store.Store }

func (failingStore) Incr(context.Context, string, time.Duration) (int64, error) {
	return 0, context.DeadlineExceeded
}

// Who a counter counts: the signed-in user, the client address when
// nobody is or the limit is keyed ip, a live session without a request.
func TestLimitClient(t *testing.T) {
	l := newLimits(store.NewMemory(nil), nil, nil)
	r, _ := http.NewRequest("GET", "/x", nil)
	r.RemoteAddr = "9.8.7.6:1234"
	lim := &host.Limit{Rate: 1}
	if c := l.client(context.Background(), r, lim, ""); c != "i:9.8.7.6" {
		t.Fatalf("anonymous: %q", c)
	}
	vc := &visitorCtx{r: r, key: "k"}
	vc.ident.key, vc.ident.done, vc.ident.uid = "k", true, "7"
	ctx := context.WithValue(context.Background(), visitorKey{}, vc)
	if c := l.client(ctx, r, lim, ""); c != "u:7" {
		t.Fatalf("signed in: %q", c)
	}
	if c := l.client(ctx, r, &host.Limit{Rate: 1, Key: "ip"}, ""); c != "i:9.8.7.6" {
		t.Fatalf("keyed ip: %q", c)
	}
	if c := l.client(ctx, nil, &host.Limit{Rate: 1, Key: "ip"}, "s1"); c != "i:9.8.7.6" {
		t.Fatalf("an event reads the upgrade's address: %q", c)
	}
	vc2 := &visitorCtx{}
	ctx2 := context.WithValue(context.Background(), visitorKey{}, vc2)
	if c := l.client(ctx2, nil, lim, "s1"); c != "s:s1" {
		t.Fatalf("no request: %q", c)
	}
	// resolve: a declared limit wins, else the app's, else none
	if lm, sc := l.resolve(lim, "e:GET /x"); lm != lim || sc != "e:GET /x" {
		t.Fatalf("resolve declared: %v %q", lm, sc)
	}
	if lm, _ := l.resolve(nil, ""); lm != nil {
		t.Fatalf("resolve without an app limit: %v", lm)
	}
	l.app = &host.Limit{Rate: 9}
	if lm, sc := l.resolve(nil, ""); lm != l.app || sc != "app" {
		t.Fatalf("resolve the app's: %v %q", lm, sc)
	}
}

// The app-wide limit (--ratelimit; [server.ratelimit] in vuka.toml) is
// one budget per client across the app's pages and endpoints.
func TestAppLimitEndToEnd(t *testing.T) {
	answer := func(req host.Request) (host.Response, error) {
		return host.Response{Body: jsonBody("ok")}, nil
	}
	h, _ := newEndpointHost(t, answer)
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["endpoints"] = []any{map[string]any{"method": "GET", "path": "/open"}}
	raw, _ := json.Marshal(m)
	base, _, _, _ := startEngineReady(t, h, Config{RateLimit: "2/1h"}, map[string]any{"manifest": json.RawMessage(raw), "caps": []string{"endpoints", "session"}})

	if code, _ := get(t, base+"/"); code != 200 {
		t.Fatalf("GET /: %d", code)
	}
	if res, _ := do(t, "GET", base+"/open", "", nil); res.StatusCode != 200 {
		t.Fatalf("GET /open: %d", res.StatusCode)
	}
	res, body := do(t, "GET", base+"/open", "", nil)
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || !strings.Contains(body, "too many requests") {
		t.Fatalf("the app's budget: %d %q %s", res.StatusCode, res.Header.Get("Retry-After"), body)
	}
	// the engine's own routes are never counted
	if res, _ := do(t, "GET", base+"/_vuka/live", "", nil); res.StatusCode == http.StatusTooManyRequests {
		t.Fatalf("/_vuka/live: %d", res.StatusCode)
	}
}

// --ratelimit's grammar: "rate", "rate+burst", "rate/per", "rate+burst/per",
// "off".
func TestRateLimitFlag(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want *host.Limit
	}{
		{"600", &host.Limit{Rate: 600}},
		{"600+50", &host.Limit{Rate: 600, Burst: 50}},
		{"600/1m", &host.Limit{Rate: 600, Per: "1m0s"}},
		{"10+5/30s", &host.Limit{Rate: 10, Burst: 5, Per: "30s"}},
		{"off", nil},
	} {
		got, err := parseRateLimit(tc.in)
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
			t.Fatalf("%q: %+v, want %+v", tc.in, got, tc.want)
		}
	}
	for _, in := range []string{"", "x", "0", "-1", "5+x", "5/2h", "5/ms", "5+2+1"} {
		if _, err := parseRateLimit(in); err == nil {
			t.Fatalf("%q: no error", in)
		}
	}
}

// BenchmarkLimitTake measures the limit check's own cost on the memory
// store: a refused request (over the cap) and an allowed one.
func BenchmarkLimitTake(b *testing.B) {
	l := newLimits(store.NewMemory(nil), nil, nil)
	lim := &host.Limit{Rate: 1_000_000_000, Per: "1h"} // never refuses: the allowed path
	ctx := context.Background()
	b.Run("allowed", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			l.take(ctx, "p:/x", "i:1.2.3.4", lim)
		}
	})
	refuse := &host.Limit{Rate: 1, Per: "1h"}
	l.take(ctx, "p:/y", "i:1.2.3.4", refuse) // spend it
	b.Run("refused", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			l.take(ctx, "p:/y", "i:1.2.3.4", refuse)
		}
	})
}
