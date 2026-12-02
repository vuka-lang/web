package web

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/vuka/v2/diag"
)

// TestVarFunc: a VarFunc's variable reads as a struct processor's do —
// its func run once per request however many reads, not at all when none
// reads it, Var[any] its value — and RefreshVars runs it again on the
// next read.
func TestVarFunc(t *testing.T) {
	var runs atomic.Int64
	site := VarFunc("site", func(ctx context.Context) (any, error) {
		n := runs.Add(1)
		return map[string]any{"title": "Shop", "run": n}, nil
	})
	app := New(Only("none"), ContextProcessors(siteContext, site))
	app.Get("/", func() ui.Node {
		return ui.El("p", nil, show[any]("site"), show[any]("site"), show[string]("siteName"))
	})
	app.Get("/refresh", func(ctx context.Context) ui.Node {
		return ui.El("p", nil, show[any]("site"), ui.NodeFunc(func(ctx context.Context, w io.Writer) error {
			RefreshVars(ctx, "site")
			return nil
		}), show[any]("site"))
	})
	app.Get("/none", func() ui.Node { return ui.Text("nothing") })
	h := app.Handler()
	_, body, _ := do(t, h, "GET", "/", "")
	if !strings.Contains(body, "site=map[run:1 title:Shop];site=map[run:1 title:Shop];siteName=Shop;") || runs.Load() != 1 {
		t.Fatalf("body %s, %d runs", body, runs.Load())
	}
	do(t, h, "GET", "/none", "")
	if runs.Load() != 1 {
		t.Fatalf("a page reading nothing ran it: %d", runs.Load())
	}
	_, body, _ = do(t, h, "GET", "/refresh", "")
	if !strings.Contains(body, "site=map[run:2 title:Shop];site=map[run:3 title:Shop];") {
		t.Fatalf("refreshed: %s", body)
	}
	for _, c := range []struct {
		procs []any
		want  string
	}{
		{[]any{VarFunc("site", nil)}, `web.VarFunc("site")`},
		{[]any{VarFunc("9x", site.dyn.fn)}, `web.VarFunc("9x")`},
		{[]any{site, VarFunc("site", site.dyn.fn)}, `the template variable "site" is given by web.VarFunc("site") and by web.VarFunc("site")`},
		{[]any{Auth(site, "gate")}, "nothing guarding variables"},
	} {
		err := New(Only("none"), ContextProcessors(c.procs...)).Build()
		if err == nil || !strings.Contains(err.Error(), c.want) || diag.Of(err) == "" {
			t.Errorf("Build: %v; want %q", err, c.want)
		}
	}
	if err := New(Only("none"), ContextProcessors(site, VarFunc("other", site.dyn.fn))).Build(); err != nil {
		t.Errorf("two VarFuncs: %v", err)
	}
}
