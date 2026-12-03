package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Identity (vuka-lang/web#180): the engine loads a signed-in visitor's
// user from the host with the load_user call.

var _ host.UserLoader = Bridge{}

// LoadUser asks the host for the user whose id req.ID is: the load_user
// call, waiting for its reply.
func (b Bridge) LoadUser(ctx context.Context, req host.LoadUserRequest) (host.LoadUserResult, error) {
	var res host.LoadUserResult
	err := b.C.Call(ctx, "load_user", req, &res)
	return res, err
}

// serveLoadUser is Serve's load_user: ok false when b loads no users.
func serveLoadUser(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	ul, ok := b.(host.UserLoader)
	if !ok {
		return nil, false, nil
	}
	var req host.LoadUserRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	r, err := ul.LoadUser(ctx, req)
	return r, true, err
}
