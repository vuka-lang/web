package hostengine

import (
	"fmt"
	"os"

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
// path. The directory is opened as an os.Root: a path or a symlink leading
// out of it is refused.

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
