package hostengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/crontest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Crons (#187) over the real socket: the manifest's crons run on Go's
// scheduler — here on a virtual clock, tick by tick — each tick a cron
// call to the host carrying the cron's name and its tick; a failing run
// is logged as a Go cron's and the schedule goes on; run_cron and the
// toolbar's Run now run one at once; a spec Go's parser refuses, or crons
// from a host without the cap, fail ready.

// cronHost is a test host answering cron: it records each call; "fail"
// fails.
type cronHost struct {
	*hosttest.Fake
	mu    sync.Mutex
	calls []hostproto.CronRequest
	seen  chan hostproto.CronRequest
}

func (h *cronHost) Cron(_ context.Context, req hostproto.CronRequest) error {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	h.mu.Unlock()
	h.seen <- req
	if req.Name == "fail" {
		return &host.Error{Code: "handler_failed", Message: "RuntimeError: the mail server is down"}
	}
	return nil
}

// next is the next cron call the host got.
func (h *cronHost) next(t *testing.T) hostproto.CronRequest {
	t.Helper()
	select {
	case r := <-h.seen:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no cron call")
		return hostproto.CronRequest{}
	}
}

func newCronHost(t *testing.T) (*testHost, *cronHost) {
	t.Helper()
	ch := &cronHost{Fake: hosttest.NewFake(hosttest.Behaviors()), seen: make(chan hostproto.CronRequest, 64)}
	dir, err := os.MkdirTemp("", "vkc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{Fake: ch.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, hostproto.Serve(ch))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, ch
}

// cronManifest is the test app's manifest with crons.
func cronManifest(t *testing.T, crons string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	var cs any
	if err := json.Unmarshal([]byte(crons), &cs); err != nil {
		t.Fatal(err)
	}
	m["crons"] = cs
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const twoCrons = `[{"name": "sweep", "spec": "*/10 * * * *", "where": "jobs.sweep at jobs.py:4"},
	{"name": "fail", "spec": "@every 1m"}]`

// slogTo sends the default logger's records (the scheduler's) to a buffer
// for the test.
func slogTo(t *testing.T) *syncBuf {
	var out syncBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &out
}

func TestEngineCronsTick(t *testing.T) {
	clock := crontest.NewClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	testCronClock = clock
	t.Cleanup(func() { testCronClock = nil })
	logs := slogTo(t)
	apps := make(chan *web.App, 1)
	testCronApp = func(a *web.App) { apps <- a }
	t.Cleanup(func() { testCronApp = nil })
	h, ch := newCronHost(t)
	_, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": cronManifest(t, twoCrons), "caps": []string{"crons"}})
	if js(ready.Caps) != `["crons"]` {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	app := <-apps
	if !clock.WaitTimers(2) {
		t.Fatal("the scheduler isn't waiting for both crons' ticks")
	}
	// minute by minute: "fail" ticks each minute, failing; "sweep" at 10:10
	got := map[string][]string{}
	for range 10 {
		clock.Advance(time.Minute)
		want := 1
		if clock.Now().Minute() == 10 {
			want = 2
		}
		for range want {
			r := ch.next(t)
			if r.Manual {
				t.Fatalf("a scheduled run marked manual: %+v", r)
			}
			got[r.Name] = append(got[r.Name], r.Tick)
		}
		// the runs done before the clock moves on: a tick finding its
		// cron's previous run still going is skipped
		if err := crontest.Wait(app); err != nil {
			t.Fatal(err)
		}
		if !clock.WaitTimers(2) {
			t.Fatalf("at %s the scheduler stopped waiting for a cron (a failed run stops nothing)", clock.Now())
		}
	}
	if js(got["sweep"]) != `["2026-12-03T10:10:00Z"]` {
		t.Fatalf("sweep's ticks %v", got["sweep"])
	}
	if len(got["fail"]) != 10 || got["fail"][0] != "2026-12-03T10:01:00Z" || got["fail"][9] != "2026-12-03T10:10:00Z" {
		t.Fatalf("fail's ticks %v", got["fail"])
	}
	// each failure is logged as a Go cron's: the cron, the host's message
	waitFor(t, "the failures logged", func() bool { return strings.Count(logs.String(), `msg="cron failed" cron=fail`) == 10 })
	if !strings.Contains(logs.String(), "RuntimeError: the mail server is down") {
		t.Fatalf("logs: %s", logs.String())
	}
}

func TestEngineCronsRealClock(t *testing.T) {
	h, ch := newCronHost(t)
	startEngineReady(t, h, Config{}, map[string]any{"manifest": cronManifest(t, `[{"name": "beat", "spec": "@every 1s"}]`), "caps": []string{"crons"}})
	a, b := ch.next(t), ch.next(t)
	ta, _ := time.Parse(hostproto.TickLayout, a.Tick)
	tb, _ := time.Parse(hostproto.TickLayout, b.Tick)
	if a.Name != "beat" || tb.Sub(ta) != time.Second {
		t.Fatalf("ticks %+v %+v", a, b)
	}
}

func TestEngineRunCron(t *testing.T) {
	testCronClock = crontest.NewClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)) // never moves: only run_cron runs them
	t.Cleanup(func() { testCronClock = nil })
	slogTo(t)
	h, ch := newCronHost(t)
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": cronManifest(t, twoCrons), "caps": []string{"crons"}})
	ctx := context.Background()

	var res map[string]any
	before := time.Now().Truncate(time.Microsecond)
	if err := pc.Call(ctx, "run_cron", map[string]any{"name": "sweep"}, &res); err != nil || len(res) != 0 {
		t.Fatalf("run_cron: %v %v", res, err)
	}
	// the call was made, and answered, before run_cron's reply
	r := ch.next(t)
	tick, err := time.Parse(hostproto.TickLayout, r.Tick)
	if r.Name != "sweep" || !r.Manual || err != nil || tick.Before(before) || time.Since(tick) > 5*time.Second {
		t.Fatalf("the cron call %+v (%v)", r, err)
	}

	var he *host.Error
	err = pc.Call(ctx, "run_cron", map[string]any{"name": "fail"}, nil)
	if !errors.As(err, &he) || he.Code != "cron_failed" || he.Message != "RuntimeError: the mail server is down" {
		t.Fatalf("run_cron fail: %v", err)
	}
	ch.next(t)
	err = pc.Call(ctx, "run_cron", map[string]any{"name": "nope"}, nil)
	if !errors.As(err, &he) || he.Code != "unknown_cron" || !strings.Contains(he.Message, `no cron named "nope"; the manifest's are sweep, fail`) {
		t.Fatalf("run_cron nope: %v", err)
	}
	err = pc.Call(ctx, "run_cron", map[string]any{}, nil)
	if !errors.As(err, &he) || he.Code != "bad_params" {
		t.Fatalf("run_cron without a name: %v", err)
	}
}

func TestEngineCronsReadyFails(t *testing.T) {
	for _, tc := range []struct {
		name, crons string
		caps        []string
		want        string
	}{
		{"no cap", twoCrons, nil, `the manifest declares crons (sweep), and the host didn't declare the "crons" cap`},
		{"bad spec", `[{"name": "a", "spec": "@hourly"}, {"name": "bad", "spec": "*/10 25 * * *"}]`, []string{"crons"}, `the manifest's crons[1] (bad): cron: "*/10 25 * * *": `},
		{"bad zone", `[{"name": "tz", "spec": "CRON_TZ=Mars/Olympus 0 7 * * *"}]`, []string{"crons"}, `the manifest's crons[0] (tz): cron: "CRON_TZ=Mars/Olympus 0 7 * * *": unknown time zone "Mars/Olympus"`},
		{"manifest", `[{"name": "a", "spec": "@hourly"}, {"name": "a", "spec": "@daily"}]`, []string{"crons"}, `crons[1] (a): a second cron named a (crons[0])`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newCronHost(t)
			done := make(chan error, 1)
			go func() {
				done <- Run(context.Background(), Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)})
			}()
			pc := <-h.conn
			t.Cleanup(func() { pc.Close() })
			err := pc.Call(context.Background(), "ready", map[string]any{"manifest": cronManifest(t, tc.crons), "caps": tc.caps}, nil)
			var he *host.Error
			if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, tc.want) {
				t.Fatalf("ready: %v, want …%s…", err, tc.want)
			}
			if err := <-done; err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run: %v", err)
			}
		})
	}
}

// The toolbar's Crons panel lists the host's crons as Go's — name, where,
// spec, next run — and its Run now makes the cron call.
func TestEngineCronsToolbar(t *testing.T) {
	t.Setenv(web.DevDirEnv, t.TempDir())
	testCronClock = crontest.NewClock(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	t.Cleanup(func() { testCronClock = nil })
	slogTo(t)
	h, ch := newCronHost(t)
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": cronManifest(t, twoCrons), "caps": []string{"crons"}})

	post := func(name string) (int, string) {
		req, _ := http.NewRequest("POST", base+"/_vuka/toolbar/crons/run?name="+name, nil)
		req.Header.Set(web.ToolbarHeader, "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(res.Body)
		return res.StatusCode, b.String()
	}
	code, body := post("sweep")
	var run struct{ ID string }
	if code != 200 || json.Unmarshal([]byte(body), &run) != nil || run.ID == "" {
		t.Fatalf("Run now: %d %s", code, body)
	}
	if r := ch.next(t); r.Name != "sweep" || !r.Manual {
		t.Fatalf("the cron call %+v", r)
	}
	if code, _ := post("nope"); code != http.StatusNotFound {
		t.Fatalf("Run now of no cron: %d", code)
	}
	waitFor(t, "the run's record done", func() bool {
		_, b := get(t, base+"/_vuka/toolbar/r/"+run.ID)
		return strings.Contains(b, `"done":true`) || strings.Contains(b, `"Done":true`)
	})
	_, panels := get(t, base+"/_vuka/toolbar/r/"+run.ID+"?panels")
	var out struct{ HTML string }
	if err := json.Unmarshal([]byte(panels), &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<code>sweep</code>`, `jobs.sweep <span class="dim">jobs.py:4</span>`, `<code>*/10 * * * *</code>`,
		`<code>fail</code>`, `host app`, `10:10:00 (in 10m0s)`, `run by hand`, `data-cron="sweep"`} {
		if !strings.Contains(out.HTML, want) {
			t.Fatalf("the Crons panel lacks %s:\n%s", want, out.HTML)
		}
	}
}
