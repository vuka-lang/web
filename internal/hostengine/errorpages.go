package hostengine

import (
	"fmt"
	"net/http"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Error pages and flash messages (#168): a host app's pages answer an
// error with the manifest's error page for its status (host.ErrorPage),
// in the engine's document, as a Go app's web.ErrorPages does — a path no
// route serves, a guard's refusal, a URL parameter that doesn't convert,
// a failed mount — and the built-in page without one. A result's flash
// messages go where web.Flash puts a Go page's: the app lists
// web.MessagesContext, so every page reads them as the template variable
// messages and they are shown once.

// hostOptions are the web options every host app has: its error pages
// and its messages.
func hostOptions(ha *host.App, m *host.Manifest) []web.Option {
	return []web.Option{
		web.ContextProcessors(web.MessagesContext),
		web.ErrorPages(func(_ *http.Request, e *web.Error) ui.Node {
			page, ok := ha.ErrorPage(e.Status, e.Error())
			if !ok {
				return nil
			}
			return document(m, fmt.Sprintf("%d %s", e.Status, http.StatusText(e.Status)), ui.RawHTML(page))
		}),
	}
}

// flashed adds a host response's flash messages to the visitor's before
// it is written: over HTTP, the cookie the next page reads.
func flashed(r *http.Request, res host.Response) error {
	return host.AddFlash(r.Context(), res.Flash)
}
