package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapCall is the "call" cap: the host runs the functions a template's
// expression names ({"call": …}, host.CallBridge).
const CapCall = "call"

// Call asks the host to run a function: the call call, waiting for its
// reply. A host that didn't declare the cap is refused here.
func (b Bridge) Call(ctx context.Context, req host.CallRequest) (host.CallResult, error) {
	if !b.Caps.Call {
		return host.CallResult{}, &host.Error{Code: "unknown_method", Message: "a template calls " + req.Name + ", and the host didn't declare the \"call\" cap: a host running functions lists it in ready's caps"}
	}
	var res host.CallResult
	err := b.C.Call(ctx, "call", req, &res)
	return res, err
}

// serveCall answers call when b is a host.CallBridge; ok false when it isn't.
func serveCall(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(host.CallBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.CallRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := cb.Call(ctx, req)
	return r, true, err
}
