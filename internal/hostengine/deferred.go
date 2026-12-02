package hostengine

import (
	"context"
	"fmt"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Deferred groups (vuka-lang/web#185): a component of the manifest
// deferring groups has them loaded by the host's load call, which the host
// declares it answers with ready's "deferred" cap. The page's first
// response shows each group's fallback; once its live socket joins, the
// groups loading at mount start, each its own call and all at once, and a
// group loading when seen starts when the browser reports its fallback in
// view. Each result is patched in as it arrives (live/host, ui.GroupLoader).

// checkDeferredCap refuses a manifest deferring groups from a host that
// didn't declare the cap.
func checkDeferredCap(m *host.Manifest, caps hostproto.Caps) error {
	if !m.HasDeferred() || caps.Deferred {
		return nil
	}
	for _, c := range m.Components {
		if len(c.Deferred) > 0 {
			return fmt.Errorf("the manifest's component %s defers groups, and the host didn't declare the %q cap: a host answering the load call lists it in ready's caps", c.Name, hostproto.CapDeferred)
		}
	}
	return nil
}

// load is b's load call: b must be a host.LoadBridge, as the bridges
// wrapping another are when it is.
func load(ctx context.Context, b host.HostBridge, req host.LoadRequest) (host.StateResult, error) {
	lb, ok := b.(host.LoadBridge)
	if !ok {
		return host.StateResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no load"}
	}
	return lb.Load(ctx, req)
}

func (b v0) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	return load(ctx, b.HostBridge, req)
}

func (t *tracker) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	return load(ctx, t.HostBridge, req)
}

func (l logged) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	r, err := load(ctx, l.HostBridge, req)
	return r, l.note("load "+req.Group+" of", req.Component, err)
}

// Load passes a load call through a host declaring "session". A load runs
// off any request, as info does, so its result writes no session.
func (b visitorBridge) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	res, err := load(ctx, b.HostBridge, req)
	if err == nil && !res.Session.Empty() {
		return host.StateResult{}, errLoadWrites
	}
	res.Session = nil
	return res, err
}

var errLoadWrites = &host.Error{Code: "bad_result", Message: "a load's result writes no session: it runs off the page's requests"}
