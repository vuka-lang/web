package viewtest_test

import (
	"net/http"
	"testing"

	"github.com/vuka-lang/web/v2/viewtest"
)

// A handler that isn't a web.App opens as one does: its static page, with
// no connection when the page has no live token.
func TestOpenHandlerServesAnyHandler(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<main><h1>Hello</h1><a href=\"/x\">x</a></main>"))
	})
	l := viewtest.OpenHandler(t, h, "/")
	l.Expect("h1").Text("Hello")
}
