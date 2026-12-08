package hostproto

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

var _ host.LoadBridge = Bridge{}

// Load runs a deferred group's loader in the host (vuka-lang/web#185): the
// load call, waiting for its reply. A result's subscribe is dropped: a
// load changes the group's fields, nothing else.
func (b Bridge) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	var res host.StateResult
	if !b.Caps.Signals {
		req.Signals = nil
	}
	err := b.C.Call(ctx, "load", req, &res)
	res.Subscribe = nil
	res.Signals = nil
	return res, err
}
