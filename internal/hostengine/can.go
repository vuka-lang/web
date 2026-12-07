package hostengine

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

// ctx.can(ability, record) (ui's can.go): the template asks the host
// whether the visitor may do the ability to the record, and the host
// answers with its policy, for the visitor the call carries.

// canCall is b's can call: b must be a host.CanBridge, as the bridges
// wrapping another are when it is.
func canCall(ctx context.Context, b host.HostBridge, req host.CanRequest) (host.CanResult, error) {
	cb, ok := b.(host.CanBridge)
	if !ok {
		return host.CanResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no can"}
	}
	return cb.Can(ctx, req)
}

func (b v0) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	return canCall(ctx, b.HostBridge, req)
}

func (t *tracker) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	return canCall(ctx, t.HostBridge, req)
}

func (l logged) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	r, err := canCall(ctx, l.HostBridge, req)
	return r, l.note("can", req.Ability, err)
}

func (b limitedBridge) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	return canCall(ctx, b.HostBridge, req)
}

// Can gives a can call the visitor it is for.
func (b visitorBridge) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.CanResult{}, err
	}
	return canCall(ctx, b.HostBridge, req)
}
