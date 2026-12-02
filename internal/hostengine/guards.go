package hostengine

import (
	"context"
	"errors"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Guards (#164): a route of the manifest naming guards asks the host each,
// in order, before its page renders — the guard call, which the host
// declares it answers with ready's "guards" cap. A guard's redirect is a
// web.Redirect, which the page's request answers with a 302 and a live
// navigation or join with a redirect reply; a refusal answers with its
// status (host.GuardRefusal), the engine's error page.

// guardPage runs the guards of the route at routePath for the page whose
// URL ctx carries.
func guardPage(ctx context.Context, ha *host.App, routePath string) error {
	u := ui.PageURL(ctx)
	if u == nil {
		return nil
	}
	err := ha.GuardRoute(ctx, routePath, u.RequestURI())
	var r *host.GuardRedirect
	if errors.As(err, &r) {
		return web.Redirect(r.URL)
	}
	return err
}

// guardedRoute is the path of the first route of m naming guards.
func guardedRoute(m *host.Manifest) (string, bool) {
	for _, r := range m.Routes {
		if len(r.Guards) > 0 {
			return r.Path, true
		}
	}
	return "", false
}

// guard is b's guard call: b must be a host.GuardBridge, as the bridges
// wrapping another are when it is.
func guard(ctx context.Context, b host.HostBridge, req host.GuardRequest) (host.GuardResult, error) {
	gb, ok := b.(host.GuardBridge)
	if !ok {
		return host.GuardResult{}, &host.Error{Code: "unknown_method", Message: "the host takes no guard"}
	}
	return gb.Guard(ctx, req)
}

func (b v0) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	return guard(ctx, b.HostBridge, req)
}

func (t *tracker) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	return guard(ctx, t.HostBridge, req)
}

func (l logged) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	r, err := guard(ctx, l.HostBridge, req)
	return r, l.note("guard "+req.Guard+" of", req.Component, err)
}
