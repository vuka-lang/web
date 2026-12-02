package web

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
)

// An app with ErrorPages answers its HTML errors with the page it gives —
// a handler's error, and a GET of a path no route serves — and keeps the
// built-in answers otherwise: JSON, a nil page, a script's request.
func TestErrorPages(t *testing.T) {
	a := New(Only(pkgOf(t)), ErrorPages(func(r *http.Request, e *Error) ui.Node {
		if e.Status == http.StatusTeapot {
			return nil
		}
		return ui.RawHTML("<p class=\"err\">" + http.StatusText(e.Status) + ": " + e.Error() + "</p>")
	}))
	a.Get("/forbidden", func(context.Context) (ui.Node, error) { return nil, Forbidden })
	a.Get("/teapot", func(context.Context) (ui.Node, error) { return nil, Status(http.StatusTeapot, "short and stout") })
	a.Get("/api", func() (string, error) { return "", Forbidden })
	h := a.Handler()
	for _, tc := range []struct {
		path, accept string
		code         int
		want         string
	}{
		{"/forbidden", "text/html", 403, `<!doctype html>` + "\n" + `<p class="err">Forbidden: forbidden</p>`},
		{"/nope", "text/html", 404, `<p class="err">Not Found: not found</p>`},
		{"/teapot", "text/html", 418, `<h1>I'm a teapot</h1>`},
		{"/nope", "application/json", 404, "404 page not found"},
		{"/api", "application/json", 403, `"status":403`},
	} {
		code, body, headers := do(t, h, "GET", tc.path, "", "Accept", tc.accept)
		if code != tc.code || !strings.Contains(body, tc.want) {
			t.Errorf("GET %s (%s): %d %s", tc.path, tc.accept, code, body)
		}
		if tc.accept == "text/html" && headers.Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("GET %s: %v", tc.path, headers)
		}
	}
	// a path served by another method answers 405, its page too
	if code, body, _ := do(t, h, "POST", "/forbidden", "", "Accept", "text/html"); code != 405 || !strings.Contains(body, `<p class="err">Method Not Allowed`) {
		t.Errorf("POST /forbidden: %d %s", code, body)
	}
}
