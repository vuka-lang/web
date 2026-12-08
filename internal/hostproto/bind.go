package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapBind is the "bind" cap: the host answers the change call, which a
// manifest whose components declare on_change needs (vuka-lang/vuka#639).
const CapBind = "bind"

var _ host.ChangeBridge = Bridge{}

// Change tells the host the fields a browser's write of a bound field
// changed: the change call, waiting for its reply.
func (b Bridge) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	if !b.Caps.Signals {
		req.Signals = nil
	}
	return b.state(ctx, "change", req)
}

// serveChange answers change when b is a host.ChangeBridge; ok false
// when it isn't.
func serveChange(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(host.ChangeBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.ChangeRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := cb.Change(ctx, req)
	return r, true, err
}
