package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Bridge is the engine's calls of its host over c: host components'
// mount, event and info as calls, each waiting for its reply, and unmount
// sent without waiting (the protocol makes it fire-and-forget, and a
// session calls it holding its lock).
type Bridge struct{ C *Conn }

var _ host.HostBridge = Bridge{}

func (b Bridge) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	var res host.MountResult
	err := b.C.Call(ctx, "mount", req, &res)
	return res, err
}

func (b Bridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	var res host.StateResult
	err := b.C.Call(ctx, "event", req, &res)
	return res, err
}

func (b Bridge) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	var res host.StateResult
	err := b.C.Call(ctx, "info", req, &res)
	return res, err
}

// Unmount sends unmount without waiting (Conn.NotifyAsync) and returns
// at once.
func (b Bridge) Unmount(_ context.Context, req host.UnmountRequest) error {
	b.C.NotifyAsync("unmount", req)
	return nil
}

// Serve is the host's side of b's calls: a Handler answering mount,
// event, info and unmount by calling b — what a host written in Go
// (tests, an in-process host) serves over a Conn.
func Serve(b host.HostBridge) Handler {
	return func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "mount":
			var req host.MountRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Mount(ctx, req)
		case "event":
			var req host.EventRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Event(ctx, req)
		case "info":
			var req host.InfoRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return b.Info(ctx, req)
		case "unmount":
			var req host.UnmountRequest
			if err := unmarshal(params, &req); err != nil {
				return nil, err
			}
			return nil, b.Unmount(ctx, req)
		}
		return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
	}
}

func unmarshal(params json.RawMessage, v any) error {
	if err := json.Unmarshal(params, v); err != nil {
		return &host.Error{Code: "bad_params", Message: err.Error()}
	}
	return nil
}
