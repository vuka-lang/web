package web

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// A host that embeds the engine turns the toolbar on with WithToolbar,
// whatever VUKA_ENV says; without it the pages carry none.
func TestWithToolbarShowsItWithoutDevEnv(t *testing.T) {
	for _, on := range []bool{false, true} {
		toolbarInTests = true
		defer func() { toolbarInTests = false }()
		var app *App
		if on {
			app = pagesApp(WithToolbar(), NoTailwind())
		} else {
			app = pagesApp(NoTailwind())
		}
		if got := app.Toolbar(); got != on {
			t.Fatalf("WithToolbar=%v: Toolbar() = %v", on, got)
		}
		w := httptest.NewRecorder()
		app.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/bench", nil))
		if has := strings.Contains(w.Body.String(), "toolbar"); has != on {
			t.Fatalf("WithToolbar=%v: page has toolbar markup = %v", on, has)
		}
	}
}
