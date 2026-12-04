package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapJobs is the "jobs" cap: the host answers the job call, which a
// manifest declaring jobs needs, and may call the engine's job_enqueue,
// job_get, job_cancel, job_list and job_progress (vuka-lang/web#230).
const CapJobs = "jobs"

// PermanentCode is the err code a job call answers with for a failure no
// retry can mend: the run fails and spends what retries were left.
const PermanentCode = "job_permanent"

// CancelledCode is the err code a job call answers with once job_progress
// told the run to stop: the engine settles the job as its state says —
// cancelled for a cancel, pending again (the attempt unspent) for a
// shutdown.
const CancelledCode = "job_cancelled"

// JobRequest is the job call's params: one attempt of an enqueued job.
// Args is the JSON array job_enqueue carried; Attempt counts from 1;
// Enqueued is when it was enqueued (RFC 3339); User the enqueuer's user
// id, when the enqueue carried one.
type JobRequest struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Queue    string          `json:"queue"`
	Args     json.RawMessage `json:"args,omitempty"`
	Attempt  int             `json:"attempt"`
	Enqueued string          `json:"enqueued"`
	User     string          `json:"user,omitempty"`
}

// JobBridge is a bridge whose host answers the job call.
type JobBridge interface {
	Job(ctx context.Context, req JobRequest) error
}

var _ JobBridge = Bridge{}

// Job runs a job of the host: the job call, waiting for its reply. The
// host's result is {}; an err frame is the attempt's failure — the code
// PermanentCode one no retry gets.
func (b Bridge) Job(ctx context.Context, req JobRequest) error {
	var res json.RawMessage
	return b.C.Call(ctx, "job", req, &res)
}

// serveJob answers job when b is a JobBridge; ok false when it isn't.
func serveJob(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	jb, ok := b.(JobBridge)
	if !ok {
		return nil, false, nil
	}
	var req JobRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	if err := jb.Job(ctx, req); err != nil {
		return nil, true, err
	}
	return struct{}{}, true, nil
}
