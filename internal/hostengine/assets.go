package hostengine

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"

	"github.com/vuka-lang/web/v2"
)

// Static assets: the manifest's "assets" names a directory of the host's
// files, served at the root through app.Static — the mount a Go app serves
// its files with — so a Go app's rules hold: a file's ETag is a hash of its
// content; its name carrying a content hash (logo.3f9a1c2b.png) makes it
// immutable, else it is revalidated on each use; the .br or .gz beside it,
// or an encoding made once, goes to a browser taking one; a directory is
// its index.html, never a listing; a dotfile or anything under a dot
// directory but .well-known, and a path no file is at, are 404s. Each
// request opens the file afresh (its ETag kept by size and modification
// time), so a file the host changes or adds is served as it now is.
//
// Page routes, endpoints and the engine's own paths (/_vuka/…) are more
// specific than the mount's pattern, so they win over a file at the same
// path; a GET to a path only another method's endpoint takes is the
// mount's, so a 404 without a file there, not a 405. The directory is
// opened as an os.Root: a path or a symlink leading out of it is refused.
// A file's response sets no visitor cookie (visitor.go), which would make
// it uncacheable.

// mountAssets mounts dir's files at the root of app; "" mounts none. A
// path that isn't a directory fails the app, so ready.
func mountAssets(app *web.App, dir string) error {
	if dir == "" {
		return nil
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("the manifest's assets: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("the manifest's assets: %s isn't a directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("the manifest's assets: %w", err)
	}
	app.Static("/", root.FS())
	return nil
}

// assetRequests reports whether a request is a GET or HEAD the mount
// answers with a file: one is at its path and no page route, endpoint or
// engine path takes it. Nil without assets.
func assetRequests(m *host.Manifest) func(*http.Request) bool {
	if m.Assets == "" {
		return nil
	}
	root, err := os.OpenRoot(m.Assets)
	if err != nil {
		return nil // NewApp reports it
	}
	fsys := root.FS()
	routes := http.NewServeMux()
	take := func(pattern string) {
		defer func() { recover() }() // a clash: the app's Build reports it
		routes.Handle(pattern, http.NotFoundHandler())
	}
	take("/_vuka/")
	for _, r := range m.Routes {
		take(http.MethodGet + " " + muxPattern(r.Path))
	}
	for _, ep := range m.Endpoints {
		take(ep.Method + " " + muxPattern(ep.Path))
	}
	return func(r *http.Request) bool {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		if _, pattern := routes.Handler(r); pattern != "" {
			return false
		}
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "."
		}
		fi, err := fs.Stat(fsys, name)
		if err == nil && fi.IsDir() {
			fi, err = fs.Stat(fsys, path.Join(name, "index.html"))
		}
		return err == nil && !fi.IsDir()
	}
}
