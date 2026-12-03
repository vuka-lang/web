package hostengine

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Named routes (vuka-lang/web#189): the manifest names every route and
// endpoint (host.Manifest's check), and the app registers each under its
// name, as a Go app's folder routes are. A host tree's links carry the
// request's mount prefix as web.Route's do, and each call the engine makes
// for a request tells the host that prefix ("base"), so the links its
// handlers write carry it too.

func init() {
	host.MountPrefix = func(ctx context.Context) string { return web.MountPath(ctx, "") }
}
