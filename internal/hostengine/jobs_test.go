package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Background jobs (#230) over the real socket: job_enqueue puts a job on
// its queue in the store, the engine claims it under a lease and runs it
// as the host's job call, a failed attempt is retried after a backoff, a
// permanent failure and run-out retries fail it, unique enqueues
// coalesce, a delayed job waits and job_cancel ends it, job_get and
// job_list read the records, job_progress carries progress back and tells
// a cancelled run to stop — and a manifest with jobs from a host without
// the cap fails ready.

// jobHost is a test host answering job: it records each call. A name
// prefixed "fail" fails its first n attempts (failN), "permanent" always,
// permanently; "wait" calls job_progress until it is told to stop.
type jobHost struct {
	*hosttest.Fake
	conn  func() *hostproto.Conn
	mu    sync.Mutex
	calls []hostproto.JobRequest
	seen  chan hostproto.JobRequest
	failN int
}

func (h *jobHost) Job(ctx context.Context, req hostproto.JobRequest) error {
	h.mu.Lock()
	h.calls = append(h.calls, req)
	h.mu.Unlock()
	h.seen <- req
	switch {
	case req.Name == "permanent":
		return &host.Error{Code: hostproto.PermanentCode, Message: "the address is bad"}
	case strings.HasPrefix(req.Name, "fail") && req.Attempt <= h.failN:
		return &host.Error{Code: "handler_failed", Message: "RuntimeError: the mail server is down"}
	case req.Name == "wait":
		for {
			var res struct {
				Stop bool `json:"stop"`
			}
			if err := h.conn().Call(ctx, "job_progress", map[string]any{"id": req.ID, "done": 1, "total": 10}, &res); err != nil {
				return err
			}
			if res.Stop {
				return &host.Error{Code: "job_cancelled", Message: "told to stop"}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	return nil
}

func (h *jobHost) next(t *testing.T) hostproto.JobRequest {
	t.Helper()
	select {
	case r := <-h.seen:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no job call")
		return hostproto.JobRequest{}
	}
}

func (h *jobHost) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.calls)
}

func newJobHost(t *testing.T) (*testHost, *jobHost) {
	t.Helper()
	jh := &jobHost{Fake: hosttest.NewFake(hosttest.Behaviors()), seen: make(chan hostproto.JobRequest, 64)}
	dir, err := os.MkdirTemp("", "vkj")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{Fake: jh.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var pc *hostproto.Conn
	var mu sync.Mutex
	jh.conn = func() *hostproto.Conn { mu.Lock(); defer mu.Unlock(); return pc }
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		mu.Lock()
		pc = hostproto.New(c, hostproto.Serve(jh))
		mu.Unlock()
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, jh
}

// smallJobNumbers shrinks the lease, poll and backoff for a test.
func smallJobNumbers(t *testing.T) {
	t.Helper()
	jobTest = &[3]time.Duration{300 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond}
	t.Cleanup(func() { jobTest = nil })
}

// jobsManifest is the test app's manifest with jobs.
func jobsManifest(t *testing.T, jobs string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	var js any
	if err := json.Unmarshal([]byte(jobs), &js); err != nil {
		t.Fatal(err)
	}
	m["jobs"] = js
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const testJobs = `[
	{"name": "send", "retries": 0},
	{"name": "fail.then.send", "queue": "mail", "retries": 2},
	{"name": "permanent", "retries": 3},
	{"name": "digest", "unique": 60},
	{"name": "wait", "timeout": 30}]`

func jobCall(t *testing.T, pc *hostproto.Conn, method string, params any) map[string]any {
	t.Helper()
	var res map[string]any
	if err := pc.Call(context.Background(), method, params, &res); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return res
}

func waitState(t *testing.T, pc *hostproto.Conn, id, state string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		res := jobCall(t, pc, "job_get", map[string]any{"id": id})
		if job, _ := res["job"].(map[string]any); job != nil && job["state"] == state {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job %s never reached %s: %v", id, state, res)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEngineJobsRun(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	_, pc, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	if js(ready.Caps) != `["jobs"]` {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "send", "args": []any{"pat", 7}, "user": "u1"})
	id, _ := res["id"].(string)
	if id == "" || res["existing"] != nil {
		t.Fatalf("job_enqueue: %v", res)
	}
	req := jh.next(t)
	if req.ID != id || req.Name != "send" || req.Queue != "default" || req.Attempt != 1 || req.User != "u1" || string(req.Args) != `["pat",7]` {
		t.Fatalf("job call: %+v args=%s", req, req.Args)
	}
	job := waitState(t, pc, id, "done")
	if job["attempt"] != float64(1) || job["user"] != "u1" || job["started"] == nil || job["finished"] == nil {
		t.Fatalf("done job: %v", job)
	}
	// job_list sees it among the finished
	l := jobCall(t, pc, "job_list", map[string]any{"queue": "default"})
	jobs, _ := l["jobs"].([]any)
	found := false
	for _, j := range jobs {
		if j.(map[string]any)["id"] == id {
			found = true
		}
	}
	if !found {
		t.Fatalf("job_list: %v", l)
	}
}

func TestEngineJobsRetry(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	jh.failN = 1
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "fail.then.send"})
	id := res["id"].(string)
	if r1 := jh.next(t); r1.Attempt != 1 || r1.Queue != "mail" {
		t.Fatalf("first attempt: %+v", r1)
	}
	if r2 := jh.next(t); r2.Attempt != 2 || r2.ID != id {
		t.Fatalf("second attempt: %+v", r2)
	}
	job := waitState(t, pc, id, "done")
	if job["attempt"] != float64(2) {
		t.Fatalf("done after retry: %v", job)
	}
}

func TestEngineJobsRetriesRunOut(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	jh.failN = 99
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "fail.then.send"})
	id := res["id"].(string)
	job := waitState(t, pc, id, "failed")
	if job["attempt"] != float64(3) {
		t.Fatalf("failed job: %v", job)
	}
	if e, _ := job["error"].(map[string]any); e == nil || e["code"] != "handler_failed" || !strings.Contains(e["message"].(string), "mail server") {
		t.Fatalf("failed job's error: %v", job["error"])
	}
	if n := jh.count(); n != 3 {
		t.Fatalf("%d attempts, want 3", n)
	}
}

func TestEngineJobsPermanent(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "permanent"})
	id := res["id"].(string)
	job := waitState(t, pc, id, "failed")
	if job["attempt"] != float64(1) {
		t.Fatalf("a permanent failure was retried: %v", job)
	}
	if e, _ := job["error"].(map[string]any); e == nil || e["code"] != hostproto.PermanentCode {
		t.Fatalf("error: %v", job["error"])
	}
	time.Sleep(200 * time.Millisecond)
	if n := jh.count(); n != 1 {
		t.Fatalf("%d attempts, want 1", n)
	}
}

func TestEngineJobsUnique(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	a := jobCall(t, pc, "job_enqueue", map[string]any{"name": "digest", "args": []any{1}})
	b := jobCall(t, pc, "job_enqueue", map[string]any{"name": "digest", "args": []any{1}})
	if a["id"] != b["id"] || b["existing"] != true {
		t.Fatalf("unique: %v then %v", a, b)
	}
	// other args are another job
	c := jobCall(t, pc, "job_enqueue", map[string]any{"name": "digest", "args": []any{2}})
	if c["id"] == a["id"] {
		t.Fatalf("unique coalesced different args: %v", c)
	}
	waitState(t, pc, a["id"].(string), "done")
	waitState(t, pc, c["id"].(string), "done")
	if n := jh.count(); n != 2 {
		t.Fatalf("%d runs, want 2", n)
	}
}

func TestEngineJobsDelayAndCancel(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "send", "delay": 60})
	id := res["id"].(string)
	job := jobCall(t, pc, "job_get", map[string]any{"id": id})["job"].(map[string]any)
	if job["state"] != "pending" || job["at"] == nil {
		t.Fatalf("pending job: %v", job)
	}
	if r := jobCall(t, pc, "job_cancel", map[string]any{"id": id}); r["cancelled"] != true {
		t.Fatalf("job_cancel: %v", r)
	}
	waitState(t, pc, id, "cancelled")
	if r := jobCall(t, pc, "job_cancel", map[string]any{"id": id}); r["cancelled"] != false {
		t.Fatalf("job_cancel twice: %v", r)
	}
	time.Sleep(200 * time.Millisecond)
	if n := jh.count(); n != 0 {
		t.Fatalf("a cancelled job ran %d times", n)
	}
}

func TestEngineJobsCancelRunning(t *testing.T) {
	smallJobNumbers(t)
	h, jh := newJobHost(t)
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	res := jobCall(t, pc, "job_enqueue", map[string]any{"name": "wait"})
	id := res["id"].(string)
	jh.next(t) // it is running, reporting progress
	waitState(t, pc, id, "running")
	// progress on the record before the cancel, so the cancelled record
	// keeps it — the first job_progress races job_cancel otherwise
	deadline := time.Now().Add(10 * time.Second)
	for {
		job := jobCall(t, pc, "job_get", map[string]any{"id": id})["job"].(map[string]any)
		if job["progress"] != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no progress reported: %v", job)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r := jobCall(t, pc, "job_cancel", map[string]any{"id": id}); r["cancelled"] != true {
		t.Fatalf("job_cancel: %v", r)
	}
	job := waitState(t, pc, id, "cancelled")
	if job["progress"] == nil {
		t.Fatalf("no progress on the record: %v", job)
	}
}

func TestEngineJobsErrors(t *testing.T) {
	h, jh := newJobHost(t)
	_ = jh
	_, pc, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{"jobs"}})
	var res map[string]any
	err := pc.Call(context.Background(), "job_enqueue", map[string]any{"name": "nope"}, &res)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "unknown_job" || !strings.Contains(he.Message, "send") {
		t.Fatalf("unknown job: %v", err)
	}
	if err := pc.Call(context.Background(), "job_enqueue", map[string]any{"name": "send", "args": map[string]any{"a": 1}}, &res); !errors.As(err, &he) || he.Code != "bad_params" {
		t.Fatalf("args not an array: %v", err)
	}
	if err := pc.Call(context.Background(), "job_enqueue", map[string]any{"name": "send", "delay": 1, "at": "2030-01-01T00:00:00Z"}, &res); !errors.As(err, &he) || he.Code != "bad_params" {
		t.Fatalf("delay and at: %v", err)
	}
	if err := pc.Call(context.Background(), "job_list", map[string]any{"queue": "nope"}, &res); !errors.As(err, &he) || he.Code != "unknown_queue" {
		t.Fatalf("unknown queue: %v", err)
	}
	if r := jobCall(t, pc, "job_get", map[string]any{"id": "nope"}); r["found"] != false {
		t.Fatalf("job_get of nothing: %v", r)
	}
}

func TestEngineJobsNeedTheCap(t *testing.T) {
	// a manifest with jobs from a host without the cap fails ready
	h, _ := newJobHost(t)
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	defer pc.Close()
	var res readyResult
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": jobsManifest(t, testJobs), "caps": []string{}}, &res)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `"jobs" cap`) {
		t.Fatalf("ready: %v", err)
	}
	<-done

	// and job_* from a host without the cap is unknown_method
	h2, _ := newJobHost(t)
	_, pc2, _, _ := startEngineReady(t, h2, Config{}, map[string]any{"manifest": json.RawMessage(hosttest.AppManifest), "caps": []string{}})
	var r map[string]any
	if err := pc2.Call(context.Background(), "job_enqueue", map[string]any{"name": "send"}, &r); !errors.As(err, &he) || he.Code != "unknown_method" {
		t.Fatalf("job_enqueue without the cap: %v", err)
	}
}

// TestJobsTakeover is the runner alone on one store: a running job whose
// lease is gone (its worker died) spends the attempt and is retried.
func TestJobsTakeover(t *testing.T) {
	smallJobNumbers(t)
	st := store.NewMemory(nil)
	defer st.Close()
	m := &host.Manifest{Jobs: []*host.Job{{Name: "send", Retries: 1}}}
	ran := make(chan hostproto.JobRequest, 4)
	r := newJobRunner(st, jobCallerFunc(func(ctx context.Context, req hostproto.JobRequest) error {
		ran <- req
		return nil
	}), m, t.Logf)
	// a record a dead worker left running, its index entry still pending
	rec := jobRecord{ID: "j1", Name: "send", Queue: "default", State: jobRunning, Attempt: 1, Retries: 1,
		Enqueued: time.Now().UTC().Format(time.RFC3339Nano), At: time.Now().UnixMilli() - 1000}
	if err := st.Set(context.Background(), jobRecKey("j1"), marshalJob(rec), 0); err != nil {
		t.Fatal(err)
	}
	idx, _ := json.Marshal(jobQueueIdx{P: []jobQueueEntry{{ID: "j1", At: rec.At}}})
	if err := st.Set(context.Background(), jobQueueKey("default"), idx, 0); err != nil {
		t.Fatal(err)
	}
	r.start()
	defer r.stop(context.Background())
	select {
	case req := <-ran:
		if req.Attempt != 2 {
			t.Fatalf("takeover ran attempt %d, want 2 (the lost run spent one)", req.Attempt)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the lost job was never taken over")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, ok, _ := st.Get(context.Background(), jobRecKey("j1"))
		var got jobRecord
		if ok && json.Unmarshal(raw, &got) == nil && got.State == jobDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never done: %s", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestJobsShutdownRequeues is a graceful stop mid-run: the run is cut
// short and the job goes back to pending with the attempt unspent, so the
// next start runs it again as attempt 1.
func TestJobsShutdownRequeues(t *testing.T) {
	smallJobNumbers(t)
	st := store.NewMemory(nil)
	defer st.Close()
	m := &host.Manifest{Jobs: []*host.Job{{Name: "send"}}}
	started := make(chan struct{}, 1)
	r := newJobRunner(st, jobCallerFunc(func(ctx context.Context, req hostproto.JobRequest) error {
		started <- struct{}{}
		<-ctx.Done() // a long run the shutdown cuts short
		return ctx.Err()
	}), m, t.Logf)
	r.start()
	if _, err := r.enqueue(context.Background(), jobEnqueueParams{Name: "send"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the job never started")
	}
	sctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	r.stop(sctx)
	raw, ok, err := st.Get(context.Background(), jobQueueKey("default"))
	if err != nil || !ok {
		t.Fatalf("the index: %v %v", ok, err)
	}
	var idx jobQueueIdx
	if json.Unmarshal(raw, &idx) != nil || len(idx.P) != 1 {
		t.Fatalf("the index after the stop: %s", raw)
	}
	raw, _, _ = st.Get(context.Background(), jobRecKey(idx.P[0].ID))
	var rec jobRecord
	if json.Unmarshal(raw, &rec) != nil || rec.State != jobPending || rec.Attempt != 0 {
		t.Fatalf("the record after the stop: %s", raw)
	}
	// a fresh runner (the next engine) runs it as attempt 1
	ran := make(chan hostproto.JobRequest, 1)
	r2 := newJobRunner(st, jobCallerFunc(func(ctx context.Context, req hostproto.JobRequest) error {
		ran <- req
		return nil
	}), m, t.Logf)
	r2.start()
	defer r2.stop(context.Background())
	select {
	case req := <-ran:
		if req.Attempt != 1 {
			t.Fatalf("attempt %d, want 1", req.Attempt)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the requeued job never ran again")
	}
}

type jobCallerFunc func(ctx context.Context, req hostproto.JobRequest) error

func (f jobCallerFunc) Job(ctx context.Context, req hostproto.JobRequest) error { return f(ctx, req) }

// BenchmarkJobsThroughput is the queue's sanity number: enqueue → claim →
// run → settle on the memory store with a no-op host, 4 workers.
func BenchmarkJobsThroughput(b *testing.B) {
	st := store.NewMemory(nil)
	defer st.Close()
	m := &host.Manifest{Jobs: []*host.Job{{Name: "send"}}}
	done := make(chan struct{}, 1024)
	r := newJobRunner(st, jobCallerFunc(func(ctx context.Context, req hostproto.JobRequest) error {
		done <- struct{}{}
		return nil
	}), m, b.Logf)
	r.start()
	defer r.stop(context.Background())
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		if _, err := r.enqueue(context.Background(), jobEnqueueParams{Name: "send"}); err != nil {
			b.Fatal(err)
		}
	}
	for n := 0; n < b.N; n++ {
		<-done
	}
}
