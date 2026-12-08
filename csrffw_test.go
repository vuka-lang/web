package web

import (
	"context"
	"github.com/vuka-lang/ui/v2"
	"net/http"
	"net/http/httptest"
	"testing"
)

// With LiveCSRF the csrfToken a template reads is the framework's: a plain
// form carries the token the framework checks, as the runtime's tag does.
func TestCSRFContextIsTheFrameworksWhenItGuardsPosts(t *testing.T) {
	app := New(Only("none"), LiveCSRF(func(r *http.Request) string { return "framework-token" }))
	app.Get("/f", func(ctx context.Context) (ui.Node, error) {
		v, err := CSRFContext(ctx)
		return ui.Text(v.CSRFToken), err
	})
	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/f", nil))
	if got := w.Body.String(); got != "framework-token" {
		t.Fatalf("csrfToken is %q", got)
	}
}
