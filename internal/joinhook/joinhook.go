// Package joinhook reaches, from the module's internal packages, the live
// connection's run of a route that package web keeps to itself: a page
// whose component isn't a web.Live type (a host component, served by
// internal/hostengine) marks the instance its tag stands for as taking a
// patch, as a Live page with an Update does.
package joinhook

import (
	"context"

	"github.com/vuka-lang/ui/v2"
)

// TakesPatch, during a live connection's run of a route (a join, or a
// navigation over the connection), gives a patch of the page the message
// msg for the instance whose tag's props are comp (live.Route.Updates):
// the page may then be kept on a patch instead of mounting afresh, the
// instance deciding (an Update method, live.URLUpdater). Outside such a
// run it does nothing. Package web sets it.
var TakesPatch = func(ctx context.Context, comp ui.Stateful, msg any) {}
