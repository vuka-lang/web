package hostengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Background jobs (vuka-lang/web#230, vuka-lang/vuka
// docs/design/host-engine.md, "Jobs"): the manifest's jobs are queued
// functions of the host. The host enqueues with job_enqueue; the engine
// keeps the queue in its store (internal/store, the same seam as the
// sessions and the crons' tick claims), claims each due job under a
// lease, and runs it as the host's job call — an engine→host call like a
// cron's tick, which the host declares it answers with ready's "jobs"
// cap. A failed attempt is retried after a backoff until the job's
// retries run out; the err code job_permanent fails it at once. Delivery
// is at least once: a worker that dies mid-run loses its lease, and the
// next engine to look spends that attempt and retries or fails the job.
// On a shared store ([server] store redis or db) jobs survive an engine's
// restart and any replica may claim them; on memory they are the one
// engine's, as its sessions are.

// The jobs' numbers: the lease under a running job (renewed at a third of
// it), the shared store's poll, how many jobs one engine runs at once per
// queue, one attempt's default timeout, how long a finished job's record
// stays readable, how many finished ids a queue's index keeps, and the
// retry backoff (base doubled per attempt, capped).
const (
	jobLease          = 30 * time.Second
	jobPoll           = time.Second
	jobQueueWorkers   = 4
	jobDefaultTimeout = 10 * time.Minute
	jobDoneTTL        = time.Hour
	jobDoneKeep       = 100
	jobBackoffBase    = 500 * time.Millisecond
	jobBackoffMax     = 5 * time.Minute
	// MaxJobArgs bounds one enqueue's args, in bytes of JSON.
	MaxJobArgs = 1 << 20
	// MaxJobList bounds job_list's reply.
	MaxJobList = 200
)

// jobTest, set by tests, shrinks the numbers: [lease, poll, backoff base].
var jobTest *[3]time.Duration

func jobNumbers() (lease, poll, base time.Duration) {
	if jobTest != nil {
		return jobTest[0], jobTest[1], jobTest[2]
	}
	return jobLease, jobPoll, jobBackoffBase
}

// A job's states.
const (
	jobPending   = "pending"
	jobRunning   = "running"
	jobDone      = "done"
	jobFailed    = "failed"
	jobCancelled = "cancelled"
)

// jobRecord is one job in the store, under jb:j:<id>: the whole truth of
// its state. The queue's index (jb:q:<queue>) only orders the pending
// ones and remembers the finished.
type jobRecord struct {
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Queue   string          `json:"queue"`
	Args    json.RawMessage `json:"args,omitempty"`
	State   string          `json:"state"`
	Attempt int             `json:"attempt"` // runs started, this one counted
	Retries int             `json:"retries"`
	Timeout float64         `json:"timeout,omitempty"` // seconds; 0 the default
	// Enqueued, Started and Finished are RFC 3339; At is unix
	// milliseconds, when a pending job is due.
	Enqueued string       `json:"enqueued"`
	At       int64        `json:"at,omitempty"`
	Started  string       `json:"started,omitempty"`
	Finished string       `json:"finished,omitempty"`
	Error    *host.Error  `json:"error,omitempty"`
	Progress *jobProgress `json:"progress,omitempty"`
	User     string       `json:"user,omitempty"`
	// Cancel asks the engine running it to stop: its next job_progress
	// answers stop, and its lease's next renewal cancels the call.
	Cancel bool `json:"cancel,omitempty"`
}

type jobProgress struct {
	Done    float64 `json:"done"`
	Total   float64 `json:"total,omitempty"`
	Message string  `json:"message,omitempty"`
}

// jobQueueIdx is a queue's index, under jb:q:<queue>: the pending jobs
// (each when it is due) and the last finished ids, newest last.
type jobQueueIdx struct {
	P []jobQueueEntry `json:"p,omitempty"`
	D []string        `json:"d,omitempty"`
}

type jobQueueEntry struct {
	ID string `json:"id"`
	At int64  `json:"at"`
}

func jobRecKey(id string) string      { return "jb:j:" + id }
func jobLeaseKey(id string) string    { return "jb:l:" + id }
func jobQueueKey(queue string) string { return store.Key("jb:q:", queue) }

// jobCaller runs one attempt in the host: hostproto.Bridge in the engine,
// a fake in tests.
type jobCaller interface {
	Job(ctx context.Context, req hostproto.JobRequest) error
}

// jobRunner is one engine's side of the app's queues: it claims due jobs
// and runs them, and answers the host's job_* calls.
type jobRunner struct {
	st     store.Store
	call   jobCaller
	jobs   map[string]*host.Job
	queues []string
	logf   func(format string, args ...any)
	id     string // this engine's holder id on the jobs' leases
	now    func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // the queue loops and the runs

	mu      sync.Mutex
	wake    map[string]chan struct{}      // a queue's nudge: enqueue, a run ending
	active  map[string]int                // runs in flight per queue
	running map[string]context.CancelFunc // a run's cancel, by job id
	downing bool                          // stopping: claim nothing, progress answers stop
}

// newJobRunner is the runner for m's jobs over st, calling the host
// through call. Nil without jobs.
func newJobRunner(st store.Store, call jobCaller, m *host.Manifest, logf func(string, ...any)) *jobRunner {
	if len(m.Jobs) == 0 {
		return nil
	}
	r := &jobRunner{st: st, call: call, jobs: map[string]*host.Job{}, queues: m.Queues(), logf: logf,
		id: randomID(), now: time.Now, wake: map[string]chan struct{}{}, active: map[string]int{}, running: map[string]context.CancelFunc{}}
	for _, j := range m.Jobs {
		r.jobs[j.Name] = j
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	for _, q := range r.queues {
		r.wake[q] = make(chan struct{}, 1)
	}
	return r
}

// start begins claiming: one loop per queue.
func (r *jobRunner) start() {
	if r == nil {
		return
	}
	for _, q := range r.queues {
		r.wg.Add(1)
		go r.work(q)
	}
}

// quiesce stops claiming and makes every running job's next progress
// answer stop: the shutdown's first move.
func (r *jobRunner) quiesce() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.downing = true
	r.mu.Unlock()
	r.cancel()
}

// stop waits for the runs in flight until ctx ends, then cancels what is
// left: a run cancelled by the shutdown goes back to pending with its
// attempt unspent, so the next engine (or the next start) runs it again.
func (r *jobRunner) stop(ctx context.Context) {
	if r == nil {
		return
	}
	r.quiesce()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	r.mu.Lock()
	for _, cancel := range r.running {
		cancel()
	}
	r.mu.Unlock()
	<-done
}

// nudge wakes a queue's loop: an enqueue, a run ending.
func (r *jobRunner) nudge(queue string) {
	r.mu.Lock()
	ch := r.wake[queue]
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// work is one queue's loop: claim what is due, sleep until the next due
// time, a nudge or the poll.
func (r *jobRunner) work(queue string) {
	defer r.wg.Done()
	_, poll, _ := jobNumbers()
	for {
		wait := r.claimDue(queue)
		if wait <= 0 || wait > poll {
			wait = poll
		}
		t := time.NewTimer(wait)
		select {
		case <-r.ctx.Done():
			t.Stop()
			return
		case <-r.wake[queue]:
			t.Stop()
		case <-t.C:
		}
	}
}

// claimDue claims and starts the queue's due jobs while this engine has a
// free slot, and returns how long until the next one is due (0: nothing
// pending).
func (r *jobRunner) claimDue(queue string) time.Duration {
	lease, _, _ := jobNumbers()
	idx, err := r.readIndex(queue)
	if err != nil {
		r.logf("jobs: queue %s: reading the index: %v", queue, err)
		return 0
	}
	now := r.now().UnixMilli()
	var next int64
	for _, ent := range idx.P {
		if r.ctx.Err() != nil {
			return 0
		}
		if ent.At > now {
			if next == 0 || ent.At < next {
				next = ent.At
			}
			continue
		}
		r.mu.Lock()
		full := r.downing || r.active[queue] >= jobQueueWorkers
		_, mine := r.running[ent.ID]
		r.mu.Unlock()
		if full {
			break
		}
		if mine {
			continue // this engine runs it now: Acquire by its own holder would renew, not refuse
		}
		got, err := r.st.Acquire(r.ctx, jobLeaseKey(ent.ID), r.id, lease)
		if err != nil || !got {
			continue // another engine's, or the store is away: the poll tries again
		}
		r.claimed(queue, ent.ID)
	}
	if next == 0 {
		return 0
	}
	return time.Duration(next-now) * time.Millisecond
}

// claimed holds the lease on id: start its next attempt, take over a run
// a dead worker lost, or tidy a stale index entry.
func (r *jobRunner) claimed(queue, id string) {
	defer func() {
		if _, held := r.runCancel(id); !held {
			r.st.Release(r.ctx, jobLeaseKey(id), r.id)
		}
	}()
	var rec jobRecord
	started := false
	_, err := store.Update(r.ctx, r.st, jobRecKey(id), func(old []byte) ([]byte, time.Duration, error) {
		started = false
		if old == nil {
			return nil, 0, errJobGone
		}
		if err := json.Unmarshal(old, &rec); err != nil {
			return nil, 0, err
		}
		switch rec.State {
		case jobPending:
			if rec.Cancel {
				return nil, 0, nil // cancelled while due: finish below
			}
			rec.State, rec.Attempt = jobRunning, rec.Attempt+1
			rec.Started = r.now().UTC().Format(time.RFC3339Nano)
			started = true
			return marshalJob(rec), 0, nil
		case jobRunning:
			// its lease was free, so the worker running it died: the
			// attempt is spent (finish settles retry or failure)
			return nil, 0, nil
		}
		return nil, 0, errJobGone // finished: a stale entry
	})
	switch {
	case errors.Is(err, errJobGone):
		r.dropEntry(queue, id, false)
		return
	case err != nil:
		r.logf("jobs: claiming %s: %v", id, err)
		return
	}
	switch {
	case started:
		r.startRun(queue, rec)
	case rec.State == jobPending && rec.Cancel:
		r.settle(queue, rec, nil, jobCancelled)
	case rec.State == jobRunning:
		lost := &host.Error{Code: "worker_lost", Message: "the worker running it went away"}
		r.settle(queue, rec, lost, "")
	}
}

var errJobGone = errors.New("the job's record is gone")

// runCancel is the cancel of id's run when this engine runs it.
func (r *jobRunner) runCancel(id string) (context.CancelFunc, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.running[id]
	return c, ok
}

// startRun runs one attempt on its own goroutine: the job call, its lease
// renewed beside it, the record settled after.
func (r *jobRunner) startRun(queue string, rec jobRecord) {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.active[queue]++
	r.running[rec.ID] = cancel
	r.mu.Unlock()
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			r.active[queue]--
			delete(r.running, rec.ID)
			r.mu.Unlock()
			cancel()
			r.st.Release(context.Background(), jobLeaseKey(rec.ID), r.id)
			r.nudge(queue)
		}()
		r.run(ctx, queue, rec)
	}()
}

func (r *jobRunner) run(ctx context.Context, queue string, rec jobRecord) {
	lease, _, _ := jobNumbers()
	timeout := jobDefaultTimeout
	if rec.Timeout > 0 {
		timeout = time.Duration(rec.Timeout * float64(time.Second))
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	renewDone := make(chan struct{})
	defer close(renewDone)
	go r.renew(cctx, cancel, rec.ID, lease, renewDone)
	err := r.call.Job(cctx, hostproto.JobRequest{
		ID: rec.ID, Name: rec.Name, Queue: rec.Queue, Args: rec.Args,
		Attempt: rec.Attempt, Enqueued: rec.Enqueued, User: rec.User,
	})
	outcome := ""
	if err != nil && cctx.Err() == nil && jobError(err).Code == hostproto.CancelledCode && r.stopping() {
		outcome = "requeue" // it stopped for the shutdown: the attempt isn't spent
	}
	if cctx.Err() != nil {
		switch {
		case ctx.Err() != nil && r.stopping():
			outcome = "requeue" // the shutdown cut it short: the attempt isn't spent
		case ctx.Err() != nil:
			outcome = jobCancelled // stop(ctx) forced it after a cancel
		default:
			err = &host.Error{Code: "timeout", Message: fmt.Sprintf("the attempt passed its timeout (%s)", timeout)}
		}
	}
	r.settle(queue, rec, err, outcome)
}

func (r *jobRunner) stopping() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.downing
}

// renew keeps the running job's lease alive and watches its record for a
// cancel: a cancel asked for (job_cancel on any engine) cancels the call.
func (r *jobRunner) renew(ctx context.Context, cancel context.CancelFunc, id string, lease time.Duration, done <-chan struct{}) {
	t := time.NewTicker(lease / 3)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if ok, err := r.st.Renew(ctx, jobLeaseKey(id), r.id, lease); err == nil && !ok {
			cancel() // the lease is another's now: stop before both run it
			return
		}
		if raw, ok, err := r.st.Get(ctx, jobRecKey(id)); err == nil && ok {
			var rec jobRecord
			if json.Unmarshal(raw, &rec) == nil && (rec.Cancel || rec.State != jobRunning) {
				cancel()
				return
			}
		}
	}
}

// settle writes a run's end: done, cancelled, failed for good, pending
// again after a backoff — or, for a shutdown's requeue, pending now with
// the attempt unspent — and keeps the queue's index true to it.
func (r *jobRunner) settle(queue string, rec jobRecord, err error, outcome string) {
	_, _, base := jobNumbers()
	finished, dropDone := false, false
	var retryAt int64
	_, uerr := store.Update(context.Background(), r.st, jobRecKey(rec.ID), func(old []byte) ([]byte, time.Duration, error) {
		if old == nil {
			return nil, 0, errJobGone
		}
		if jerr := json.Unmarshal(old, &rec); jerr != nil {
			return nil, 0, jerr
		}
		if rec.State != jobRunning && !(rec.State == jobPending && outcome == jobCancelled) {
			return nil, 0, nil // settled already (a takeover raced the worker)
		}
		now := r.now().UTC()
		finished, dropDone, retryAt = true, true, 0
		rec.Finished = now.Format(time.RFC3339Nano)
		switch {
		case outcome == "requeue":
			rec.State, rec.Attempt = jobPending, rec.Attempt-1
			rec.At, rec.Started, rec.Finished = now.UnixMilli(), "", ""
			finished, dropDone = false, false
			retryAt = rec.At
			return marshalJob(rec), 0, nil
		case outcome == jobCancelled || rec.Cancel:
			rec.State = jobCancelled
		case err == nil:
			rec.State, rec.Error = jobDone, nil
		default:
			rec.Error = jobError(err)
			if rec.Error.Code != hostproto.PermanentCode && rec.Attempt <= rec.Retries {
				// retried: pending again after the backoff
				d := jobBackoffMax
				if n := rec.Attempt - 1; n < 20 {
					d = min(base<<n, jobBackoffMax)
				}
				rec.State, rec.At = jobPending, now.Add(d).UnixMilli()
				rec.Finished = ""
				finished, dropDone = false, false
				retryAt = rec.At
				return marshalJob(rec), 0, nil
			}
			rec.State = jobFailed
		}
		return marshalJob(rec), jobDoneTTL, nil
	})
	if uerr != nil && !errors.Is(uerr, errJobGone) {
		r.logf("jobs: settling %s (%s): %v", rec.ID, rec.Name, uerr)
		return
	}
	if finished || retryAt > 0 {
		r.updateEntry(queue, rec.ID, retryAt, dropDone)
	}
	if finished && rec.State == jobFailed && r.logf != nil {
		r.logf("jobs: %s (%s) failed after %d attempt(s): %s: %s", rec.ID, rec.Name, rec.Attempt, rec.Error.Code, rec.Error.Message)
	}
	r.nudge(queue)
}

// jobError is err as a job record keeps it.
func jobError(err error) *host.Error {
	var he *host.Error
	if errors.As(err, &he) {
		return &host.Error{Code: he.Code, Message: he.Message}
	}
	return &host.Error{Code: "internal", Message: err.Error()}
}

func marshalJob(rec jobRecord) []byte {
	b, _ := json.Marshal(rec)
	return b
}

// readIndex is the queue's index.
func (r *jobRunner) readIndex(queue string) (jobQueueIdx, error) {
	var idx jobQueueIdx
	raw, ok, err := r.st.Get(r.ctx, jobQueueKey(queue))
	if err != nil || !ok {
		return idx, err
	}
	return idx, json.Unmarshal(raw, &idx)
}

// updateEntry moves id in the queue's index: at > 0 reschedules its
// pending entry, else it leaves pending — into the finished list when
// done.
func (r *jobRunner) updateEntry(queue, id string, at int64, done bool) {
	r.editIndex(queue, func(idx *jobQueueIdx) {
		for i := range idx.P {
			if idx.P[i].ID == id {
				if at > 0 {
					idx.P[i].At = at
					return
				}
				idx.P = slices.Delete(idx.P, i, i+1)
				break
			}
		}
		if done {
			idx.D = append(idx.D, id)
			if len(idx.D) > jobDoneKeep {
				idx.D = idx.D[len(idx.D)-jobDoneKeep:]
			}
		}
	})
}

// dropEntry removes id from the index: a record that is gone.
func (r *jobRunner) dropEntry(queue, id string, done bool) {
	r.updateEntry(queue, id, 0, done)
}

func (r *jobRunner) editIndex(queue string, edit func(*jobQueueIdx)) {
	_, err := store.Update(context.Background(), r.st, jobQueueKey(queue), func(old []byte) ([]byte, time.Duration, error) {
		var idx jobQueueIdx
		if old != nil {
			if err := json.Unmarshal(old, &idx); err != nil {
				return nil, 0, err
			}
		}
		edit(&idx)
		b, err := json.Marshal(idx)
		return b, 0, err
	})
	if err != nil {
		r.logf("jobs: queue %s: writing the index: %v", queue, err)
	}
}

// The host's calls (engine.go routes them here).

type jobEnqueueParams struct {
	Name  string          `json:"name"`
	Args  json.RawMessage `json:"args"`
	Delay float64         `json:"delay"` // seconds
	At    string          `json:"at"`    // RFC 3339, instead of delay
	User  string          `json:"user"`
}

type jobEnqueueResult struct {
	ID       string `json:"id"`
	Existing bool   `json:"existing,omitempty"`
}

type jobIDParams struct {
	ID string `json:"id"`
}

type jobListParams struct {
	Queue string `json:"queue"`
	Limit int    `json:"limit"`
}

type jobProgressParams struct {
	ID      string  `json:"id"`
	Done    float64 `json:"done"`
	Total   float64 `json:"total"`
	Message string  `json:"message"`
}

// jobsCall answers job_enqueue, job_get, job_cancel, job_list and
// job_progress; they need the "jobs" cap.
func (e *engine) jobsCall(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if e.app.Load() == nil {
		return nil, &host.Error{Code: "not_ready", Message: method + " before ready was answered"}
	}
	if !e.caps.Jobs {
		return nil, &host.Error{Code: "unknown_method", Message: fmt.Sprintf("%s: the host didn't declare the %q cap", method, hostproto.CapJobs)}
	}
	r := e.jobs
	switch method {
	case "job_enqueue":
		var p jobEnqueueParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if r == nil || r.jobs[p.Name] == nil {
			return nil, &host.Error{Code: "unknown_job", Message: fmt.Sprintf("job_enqueue: no job named %q; %s", p.Name, jobNames(e.manifest.Load()))}
		}
		return r.enqueue(ctx, p)
	case "job_get":
		var p jobIDParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if r == nil || p.ID == "" {
			return map[string]any{"found": false}, nil
		}
		rec, ok, err := r.get(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return map[string]any{"found": false}, nil
		}
		return map[string]any{"found": true, "job": jobJSON(rec)}, nil
	case "job_cancel":
		var p jobIDParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if r == nil || p.ID == "" {
			return map[string]any{"cancelled": false}, nil
		}
		ok, err := r.cancelJob(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"cancelled": ok}, nil
	case "job_list":
		var p jobListParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if r == nil {
			return map[string]any{"jobs": []any{}}, nil
		}
		return r.list(ctx, p)
	case "job_progress":
		var p jobProgressParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if r == nil || p.ID == "" {
			return map[string]any{"stop": true}, nil
		}
		return r.progress(ctx, p)
	}
	return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
}

func jobNames(m *host.Manifest) string {
	if m == nil || len(m.Jobs) == 0 {
		return "the manifest declares none"
	}
	names := make([]string, len(m.Jobs))
	for i, j := range m.Jobs {
		names[i] = j.Name
	}
	return "the manifest's are " + joinNames(names)
}

func joinNames(names []string) string {
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ", "
		}
		out += n
	}
	return out
}

// enqueue puts one job on its queue: its record first, then the index
// entry, so a claim never sees an entry whose record isn't there yet.
func (r *jobRunner) enqueue(ctx context.Context, p jobEnqueueParams) (any, error) {
	def := r.jobs[p.Name]
	args := p.Args
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`[]`)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(args, &items); err != nil {
		return nil, &host.Error{Code: "bad_params", Message: "job_enqueue: args: a JSON array: " + err.Error()}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, args); err != nil {
		return nil, &host.Error{Code: "bad_params", Message: "job_enqueue: args: " + err.Error()}
	}
	if compact.Len() > MaxJobArgs {
		return nil, &host.Error{Code: "too_large", Message: fmt.Sprintf("job_enqueue: the args are %d bytes of JSON, more than %d", compact.Len(), MaxJobArgs)}
	}
	args = json.RawMessage(compact.Bytes())
	now := r.now().UTC()
	at := now
	switch {
	case p.Delay < 0 || p.Delay > 30*24*60*60:
		return nil, &host.Error{Code: "bad_params", Message: fmt.Sprintf("job_enqueue: delay %v, not a number of seconds from 0 to 2592000", p.Delay)}
	case p.Delay > 0 && p.At != "":
		return nil, &host.Error{Code: "bad_params", Message: "job_enqueue: delay or at, one of them"}
	case p.Delay > 0:
		at = now.Add(time.Duration(p.Delay * float64(time.Second)))
	case p.At != "":
		t, err := time.Parse(time.RFC3339Nano, p.At)
		if err != nil {
			return nil, &host.Error{Code: "bad_params", Message: "job_enqueue: at: " + err.Error()}
		}
		if t.After(now) {
			at = t.UTC()
		}
	}
	id := randomID()
	if def.Unique > 0 {
		ukey := store.Key("jb:u:", p.Name+"\x00"+string(args))
		ttl := time.Duration(def.Unique * float64(time.Second))
		landed, err := r.st.CompareAndSwap(ctx, ukey, nil, []byte(id), ttl)
		if err != nil {
			return nil, err
		}
		if !landed {
			prev, ok, err := r.st.Get(ctx, ukey)
			if err != nil {
				return nil, err
			}
			if ok {
				return jobEnqueueResult{ID: string(prev), Existing: true}, nil
			}
			// the window ended between the swap and the read: take it
			if _, err := r.st.CompareAndSwap(ctx, ukey, nil, []byte(id), ttl); err != nil {
				return nil, err
			}
		}
	}
	rec := jobRecord{ID: id, Name: p.Name, Queue: def.JobQueue(), Args: args, State: jobPending,
		Retries: def.Retries, Timeout: def.Timeout, Enqueued: now.Format(time.RFC3339Nano), At: at.UnixMilli(), User: p.User}
	if err := r.st.Set(ctx, jobRecKey(id), marshalJob(rec), 0); err != nil {
		return nil, err
	}
	r.editIndex(rec.Queue, func(idx *jobQueueIdx) {
		idx.P = append(idx.P, jobQueueEntry{ID: id, At: rec.At})
	})
	r.nudge(rec.Queue)
	return jobEnqueueResult{ID: id}, nil
}

// get is id's record.
func (r *jobRunner) get(ctx context.Context, id string) (jobRecord, bool, error) {
	var rec jobRecord
	raw, ok, err := r.st.Get(ctx, jobRecKey(id))
	if err != nil || !ok {
		return rec, false, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, false, err
	}
	return rec, true, nil
}

// cancelJob ends a pending job now and asks a running one to stop; false
// once it is finished (or was never there).
func (r *jobRunner) cancelJob(ctx context.Context, id string) (bool, error) {
	cancelled, queue := false, ""
	_, err := store.Update(ctx, r.st, jobRecKey(id), func(old []byte) ([]byte, time.Duration, error) {
		cancelled, queue = false, ""
		if old == nil {
			return nil, 0, nil
		}
		var rec jobRecord
		if err := json.Unmarshal(old, &rec); err != nil {
			return nil, 0, err
		}
		switch rec.State {
		case jobPending:
			rec.State, rec.Cancel = jobCancelled, true
			rec.Finished = r.now().UTC().Format(time.RFC3339Nano)
			cancelled, queue = true, rec.Queue
			return marshalJob(rec), jobDoneTTL, nil
		case jobRunning:
			rec.Cancel = true
			cancelled = true
			return marshalJob(rec), 0, nil
		}
		return nil, 0, nil
	})
	if err != nil {
		return false, err
	}
	if queue != "" {
		r.updateEntry(queue, id, 0, true)
	}
	if c, ok := r.runCancel(id); ok {
		c() // this engine runs it: stop now, not at the next renewal
	}
	return cancelled, nil
}

// list is the queues' jobs: the pending ones due first, then the last
// finished, newest first.
func (r *jobRunner) list(ctx context.Context, p jobListParams) (any, error) {
	queues := r.queues
	if p.Queue != "" {
		if !slices.Contains(r.queues, p.Queue) {
			return nil, &host.Error{Code: "unknown_queue", Message: fmt.Sprintf("job_list: no queue named %q; the manifest's are %s", p.Queue, joinNames(r.queues))}
		}
		queues = []string{p.Queue}
	}
	limit := p.Limit
	if limit <= 0 || limit > MaxJobList {
		limit = 50
	}
	var ids []string
	for _, q := range queues {
		idx, err := r.readIndex(q)
		if err != nil {
			return nil, err
		}
		for _, ent := range idx.P {
			ids = append(ids, ent.ID)
		}
		for i := len(idx.D) - 1; i >= 0; i-- {
			ids = append(ids, idx.D[i])
		}
	}
	jobs := []any{}
	for _, id := range ids {
		if len(jobs) >= limit {
			break
		}
		rec, ok, err := r.get(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			jobs = append(jobs, jobJSON(rec))
		}
	}
	return map[string]any{"jobs": jobs}, nil
}

// progress keeps a running job's progress and answers whether its run
// should stop: it was cancelled, lost, or the engine is shutting down.
func (r *jobRunner) progress(ctx context.Context, p jobProgressParams) (any, error) {
	stop := r.stopping()
	_, err := store.Update(ctx, r.st, jobRecKey(p.ID), func(old []byte) ([]byte, time.Duration, error) {
		if old == nil {
			stop = true
			return nil, 0, nil
		}
		var rec jobRecord
		if err := json.Unmarshal(old, &rec); err != nil {
			return nil, 0, err
		}
		if rec.Cancel || rec.State != jobRunning {
			stop = true
		}
		if rec.State != jobRunning {
			return nil, 0, nil
		}
		rec.Progress = &jobProgress{Done: p.Done, Total: p.Total, Message: p.Message}
		return marshalJob(rec), 0, nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"stop": stop}, nil
}

// jobJSON is a record as job_get and job_list answer it.
func jobJSON(rec jobRecord) map[string]any {
	var args any = []any{}
	if len(rec.Args) > 0 {
		args = rec.Args
	}
	out := map[string]any{
		"id": rec.ID, "name": rec.Name, "queue": rec.Queue, "state": rec.State,
		"attempt": rec.Attempt, "retries": rec.Retries, "args": args, "enqueued": rec.Enqueued,
	}
	if rec.State == jobPending && rec.At > 0 {
		out["at"] = time.UnixMilli(rec.At).UTC().Format(time.RFC3339Nano)
	}
	if rec.Started != "" {
		out["started"] = rec.Started
	}
	if rec.Finished != "" {
		out["finished"] = rec.Finished
	}
	if rec.Error != nil {
		out["error"] = map[string]any{"code": rec.Error.Code, "message": rec.Error.Message}
	}
	if rec.Progress != nil {
		out["progress"] = rec.Progress
	}
	if rec.User != "" {
		out["user"] = rec.User
	}
	return out
}

// checkJobs refuses a manifest declaring jobs from a host that didn't
// declare the cap.
func checkJobs(m *host.Manifest, caps hostproto.Caps) error {
	if len(m.Jobs) > 0 && !caps.Jobs {
		return fmt.Errorf("the manifest declares jobs (%s), and the host didn't declare the %q cap: a host answering the job call lists it in ready's caps", m.Jobs[0].Name, hostproto.CapJobs)
	}
	return nil
}
