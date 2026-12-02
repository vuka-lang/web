package web

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/vuka-lang/ui/v2"
)

// ErrorPages gives the app's HTML error pages: page is asked for every
// error answering an HTML route — a handler's, a guard's or layout's
// refusal, a path parameter that doesn't parse — and for a GET of a path
// no route serves (404), and the document it returns is the response,
// with the error's status. A nil node keeps the built-in page, as does a
// node that fails to render. The error's message follows the built-in
// page's rules: a web.Error's own, else in development the failure's
// text, else the status's. An OnError handler, when set, answers first.
func ErrorPages(page func(r *http.Request, e *Error) ui.Node) Option {
	return OptionFunc(func(a *App) { a.errorPages = page })
}

// errorPage writes the app's error page for e, reporting whether it did.
func (a *App) errorPage(w http.ResponseWriter, r *http.Request, e *Error) bool {
	if a.errorPages == nil {
		return false
	}
	n := a.errorPages(r, e)
	if n == nil {
		return false
	}
	var b bytes.Buffer
	b.WriteString("<!doctype html>\n")
	if err := n.Render(r.Context(), &b); err != nil {
		return false
	}
	navError(w, r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(e.Status)
	if r.Method != http.MethodHead {
		w.Write(b.Bytes())
	}
	return true
}

// notFoundPages answers a GET for a page no route serves with the app's
// 404 page, when it has ErrorPages: the router's own 404 (a plain-text
// response) is replaced as it is written.
func (a *App) notFoundPages(next http.Handler) http.Handler {
	if a.errorPages == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead || !acceptsHTML(r) && !navigation(r) || r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&notFoundWriter{ResponseWriter: w, app: a, r: r}, r)
	})
}

// notFoundWriter passes a response through, unless it is the router's
// plain-text 404, which becomes the app's 404 page.
type notFoundWriter struct {
	http.ResponseWriter
	app      *App
	r        *http.Request
	wrote    bool // the header went out
	replaced bool // the 404 page answered: what the router writes is dropped
}

func (w *notFoundWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.wrote = true
	if code == http.StatusNotFound && strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		w.Header().Del("Content-Type")
		if w.app.errorPage(w.ResponseWriter, w.r, NotFound) {
			w.replaced = true
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *notFoundWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.replaced {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *notFoundWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok && !w.replaced {
		if !w.wrote {
			w.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}

// Unwrap is the writer inside, for http.ResponseController.
func (w *notFoundWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
