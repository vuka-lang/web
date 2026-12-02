package hostengine

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// The ui kit on host pages: a manifest whose templates render the kit
// (host.Manifest.UsesKit) gets the kit's stylesheet — ui.Styles, what a Go
// app's layout puts in its head with ui.StyleTag — linked from every page,
// before the app's own (whose tokens override the kit's), and served by
// its content's tag, immutable, revalidated by its ETag without it.

// kitCSSPath is where the engine serves the kit's stylesheet.
const kitCSSPath = "/_vuka/ui.css"

var kitTag = func() string {
	sum := sha256.Sum256([]byte(host.KitStyles()))
	return hex.EncodeToString(sum[:6])
}()

// serveKitStyles registers the kit's stylesheet on app, returning the link
// a page's head carries.
func serveKitStyles(app *web.App) ui.Node {
	etag := `"` + kitTag + `"`
	app.Handle("GET", kitCSSPath, func(w http.ResponseWriter, r *http.Request) error {
		h := w.Header()
		h.Set("Content-Type", "text/css; charset=utf-8")
		h.Set("ETag", etag)
		if r.URL.Query().Get("v") == kitTag {
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		if strings.TrimPrefix(r.Header.Get("If-None-Match"), "W/") == etag { // a compressed reply's tag is weak
			w.WriteHeader(http.StatusNotModified)
			return nil
		}
		_, err := w.Write([]byte(host.KitStyles()))
		return err
	}, web.RouteName("vuka:kit.css"))
	return ui.El("link", []ui.Attr{{Name: "rel", Value: "stylesheet"}, {Name: "href", Value: kitCSSPath + "?v=" + kitTag}})
}
