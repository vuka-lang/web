package hostproto

import (
	"context"
	"encoding/json"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Direct is a Caller over a host in the same process: the lifecycle calls
// — mount, event, info, update, unmount — and context are the bridge's Go
// methods,
// with no frames and no serialization, and every other method takes
// Serve's path without the frames (the params marshalled once, as a
// framed call would send them), so a Direct host answers exactly what a
// framed one does.
//
// What JSON framing gives for free, a Direct host promises instead: a
// call's request is read-only (its maps and slices are the engine's), and
// a result's values pass to the engine (the host keeps no reference that
// it later writes).
func Direct(b host.HostBridge) Caller {
	return direct{b: b, h: Serve(b)}
}

type direct struct {
	b host.HostBridge
	h Handler
}

func (d direct) Call(ctx context.Context, method string, params, result any) error {
	switch method {
	case "mount":
		if req, ok := params.(host.MountRequest); ok {
			res, err := d.b.Mount(ctx, req)
			if err != nil {
				return err
			}
			if p, ok := result.(*host.MountResult); ok && p != nil {
				*p = res
			}
			return nil
		}
	case "event":
		if req, ok := params.(host.EventRequest); ok {
			return d.state(result)(d.b.Event(ctx, req))
		}
	case "info":
		if req, ok := params.(host.InfoRequest); ok {
			return d.state(result)(d.b.Info(ctx, req))
		}
	case "update":
		req, ok := params.(host.UpdateRequest)
		ub, up := d.b.(host.UpdateBridge)
		if ok && up {
			return d.state(result)(ub.Update(ctx, req))
		}
	case "context":
		req, ok := params.(host.ContextRequest)
		cb, cok := d.b.(host.ContextBridge)
		if ok && cok {
			res, err := cb.Context(ctx, req)
			if err != nil {
				return err
			}
			if p, ok := result.(*host.ContextResult); ok && p != nil {
				*p = res // ContextVar.Value makes its members canonical, as a frame's decode does
			}
			return nil
		}
	case "unmount":
		if req, ok := params.(host.UnmountRequest); ok {
			return d.b.Unmount(ctx, req)
		}
	case "ping":
		return nil
	}
	// Serve's path, unframed: methods behind caps, and any params the
	// typed path didn't recognise.
	raw, err := json.Marshal(params)
	if err != nil {
		return &host.Error{Code: "bad_params", Message: err.Error()}
	}
	res, err := d.h(ctx, method, raw)
	if err != nil {
		return err
	}
	if result == nil || res == nil {
		return nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, result)
}

func (d direct) state(result any) func(host.StateResult, error) error {
	return func(res host.StateResult, err error) error {
		if err != nil {
			return err
		}
		if p, ok := result.(*host.StateResult); ok && p != nil {
			*p = res
		}
		return nil
	}
}

// NotifyAsync is the call without its reply: unmount. It runs the host on
// its own goroutine, as a framed notify leaves the sender's.
func (d direct) NotifyAsync(method string, params any) {
	go d.Call(context.Background(), method, params, nil)
}

// CarriesValues reports whether a Caller hands the call's context to the
// host as Go values — a Direct caller — so wrappers must keep the
// context's values when they re-root it. A framed caller carries none
// (a frame is JSON), so a wrapper may re-root freely.
func CarriesValues(c Caller) bool {
	_, ok := c.(direct)
	return ok
}
