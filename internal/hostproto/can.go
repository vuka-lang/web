package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// CapCan is the "can" cap: the host answers the can call, which a
// template's ctx.can(ability, record) makes with the record it reads, and
// the policy it names is the host's to decide.
const CapCan = "can"

// Can asks the host whether the visitor may do an ability to a record: the
// can call, waiting for its reply. A host that didn't declare the cap is
// refused here, with what to add.
func (b Bridge) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	if !b.Caps.Can {
		return host.CanResult{}, &host.Error{Code: "unknown_method", Message: "a template tests ability " + req.Ability + " on a record, and the host didn't declare the \"can\" cap: a host answering the can call lists it in ready's caps"}
	}
	var res host.CanResult
	err := b.C.Call(ctx, "can", req, &res)
	return res, err
}

// serveCan answers can when b is a host.CanBridge; ok false when it isn't.
func serveCan(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	cb, ok := b.(host.CanBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.CanRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := cb.Can(ctx, req)
	return r, true, err
}
