package hostproto

import (
	"context"
	"encoding/json"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapCrons is the "crons" cap: the host answers the cron call, which a
// manifest declaring crons needs (vuka-lang/web#187).
const CapCrons = "crons"

// TickLayout is a cron call's tick as text: RFC 3339 to the microsecond,
// in the zone the schedule reads its fields in (UTC offset "Z" for UTC).
const TickLayout = "2006-01-02T15:04:05.999999Z07:00"

// CronRequest is the cron call's params: the cron's name and the tick it
// runs for — the schedule's, or, run by hand (the toolbar, the host's
// run_cron), the time the run started, Manual then.
type CronRequest struct {
	Name   string `json:"name"`
	Tick   string `json:"tick"`
	Manual bool   `json:"manual,omitempty"`
}

// NewCronRequest is the cron call's params for a run of name at tick.
func NewCronRequest(name string, tick time.Time, manual bool) CronRequest {
	return CronRequest{Name: name, Tick: tick.Format(TickLayout), Manual: manual}
}

// CronBridge is a bridge whose host answers the cron call.
type CronBridge interface {
	Cron(ctx context.Context, req CronRequest) error
}

var _ CronBridge = Bridge{}

// Cron runs a cron of the host: the cron call, waiting for its reply.
// The host's result is {}; an err frame is the run's failure.
func (b Bridge) Cron(ctx context.Context, req CronRequest) error {
	var res json.RawMessage
	return b.C.Call(ctx, "cron", req, &res)
}

// serveCron answers cron when b is a CronBridge; ok false when it isn't.
func serveCron(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(CronBridge)
	if !ok {
		return nil, false, nil
	}
	var req CronRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	if err := cb.Cron(ctx, req); err != nil {
		return nil, true, err
	}
	return struct{}{}, true, nil
}
