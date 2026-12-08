package hostengine

import (
	"context"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Titles and the document (vuka-lang/vuka docs/design/host-engine.md,
// "Titles and the document head"): a page's <title> is its component's
// title, read from the URL's fields as a Go page's Title() is before its
// mount hook — so a navigation's reply carries the title of the page it
// moved to, a patch's the one its new URL gives, and the runtime sets
// document.title from it, as it does for a Go page. A component without
// a title is titled with its route's "title", else the app's name.

// pageTitle is the title of the page of c, on route r, whose URL ctx
// carries: its Title method when the host has one, called before the mount
// with the URL's fields, as a Go page's is.
func pageTitle(ctx context.Context, b host.HostBridge, m *host.Manifest, c *host.Component, r host.Route) string {
	if t, _ := c.PageInfoWith(ctx, b); t != "" {
		return t
	}
	return titleOf(m, r)
}
