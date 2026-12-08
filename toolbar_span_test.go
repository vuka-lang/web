package web

import (
	"context"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
)

// A program embedding the engine opens its own Timeline spans with Span.
func TestSpanIsOnTheTimeline(t *testing.T) {
	withToolbar(t)
	a := New(Only("none"), Dev())
	a.Get("/work", func(ctx context.Context) ui.Node {
		end := Span(ctx, "host", "mount Report (12 B)")
		end()
		return fullPage(ui.El("p", nil, ui.Text("done")))
	})
	h := a.Handler()
	page := tbDo(t, h, "GET", "/work")
	m := toolbarTagRe.FindStringSubmatch(page.body)
	if m == nil {
		t.Fatalf("no toolbar on the page:\n%s", page.body)
	}
	_, html := fetchRecord(t, h, m[1])
	if !strings.Contains(html, `<span class="kind">host</span> mount Report (12 B)`) {
		t.Fatalf("the Timeline lacks the span:\n%s", html)
	}
	// without a toolbar, Span does nothing and costs nothing
	Span(context.Background(), "host", "x")()
}
