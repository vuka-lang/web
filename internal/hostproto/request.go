package hostproto

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

var _ host.RequestBridge = Bridge{}

// ErrNoEndpoints is Request's error for a host that didn't declare the
// endpoints capability: the engine answers the endpoint 501.
var ErrNoEndpoints = &host.Error{Code: "unknown_method", Message: `the host serves no endpoints (no "endpoints" in ready's caps)`}

// Request is one hit of an endpoint: the request call, waiting for the
// host's response; ErrNoEndpoints, without a call, when the host didn't
// declare the endpoints capability.
func (b Bridge) Request(ctx context.Context, req host.Request) (host.Response, error) {
	if !b.Caps.Endpoints {
		return host.Response{}, ErrNoEndpoints
	}
	var res host.Response
	err := b.C.Call(ctx, "request", req, &res)
	return res, err
}
