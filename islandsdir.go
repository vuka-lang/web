package web

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vuka-lang/web/v2/internal/islandhook"
)

// A host app's islands (internal/hostengine): a directory its host keeps
// built by vuka islands, laid out as a Go app's built islands — its
// manifest.json, the chunks under i/ — served as a Go app's are: in
// development as vuka run's directory (VUKA_ASSETS), its manifest re-read
// when it changes and open pages told, so an island rebuilt mounts again
// without a reload; otherwise as a frontend's built islands, the
// manifest read once and the chunks, named for their content, cached for
// good.

func init() {
	islandhook.Dir = func(dir string, placed []string) any {
		return OptionFunc(func(a *App) { a.islands, a.placed = dir, placed })
	}
}

// keptIslands is the app's islands set: the directory followed in
// development, else read once.
func (a *App) keptIslands() *assetSet {
	if a.dev {
		s := &assetSet{dir: a.islands, always: true}
		if s.current(); s.loader == nil {
			s.loader, s.tag = s.loaderJS() // until the first build: islands say they aren't built yet
		}
		return s
	}
	file := filepath.Join(a.islands, "manifest.json")
	data, err := os.ReadFile(file)
	if err != nil {
		a.c.errs = append(a.c.errs, fmt.Errorf("web: the app's islands: %w (build them with vuka islands)", err))
		return nil
	}
	s := &assetSet{files: os.DirFS(a.islands)}
	if err := json.Unmarshal(data, &s.m); err != nil {
		a.c.errs = append(a.c.errs, fmt.Errorf("web: the app's islands: %s: %w", file, err))
		return nil
	}
	var missing []string
	for _, name := range a.placed {
		if s.m.Islands[name] == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		a.c.errs = append(a.c.errs, fmt.Errorf("web: the pages place islands %s hasn't built: %s (build them with vuka islands)", file, strings.Join(missing, ", ")))
		return nil
	}
	s.loader, s.tag = s.loaderJS()
	s.allow()
	return s
}
