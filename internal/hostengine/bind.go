package hostengine

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Bound fields (vuka-lang/vuka#639): a bindvalue's writes are the
// engine's to apply. The host is called only for a component declaring
// "on_change" — the change call, which the host declares it answers with
// ready's "bind" cap.

// onChangeComponent is the name of the first component of m declaring
// on_change.
func onChangeComponent(m *host.Manifest) (string, bool) {
	for _, c := range m.Components {
		if c.OnChange {
			return c.Name, true
		}
	}
	return "", false
}

// change is b's change call: b must be a host.ChangeBridge, as the
// bridges wrapping another are when it is.
func change(ctx context.Context, b host.HostBridge, req host.ChangeRequest) (host.StateResult, error) {
	cb, ok := b.(host.ChangeBridge)
	if !ok {
		return host.StateResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no change"}
	}
	return cb.Change(ctx, req)
}

func (b v0) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	return change(ctx, b.HostBridge, req)
}

func (t *tracker) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	return change(ctx, t.HostBridge, req)
}

func (l logged) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	r, err := change(ctx, l.HostBridge, req)
	return r, l.note("change", req.Component, err)
}

// Change passes a change call through a host declaring "session"; a
// result's session writes apply as an event's do.
func (b visitorBridge) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	res, err := change(ctx, b.HostBridge, req)
	return b.wrote(ctx, res, err)
}
