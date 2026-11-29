package web

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"reflect"

	"github.com/vuka-lang/ui/v2"
)

// Server functions (@ui.Server, vuka's docs/rfc/client-components.md §4.1):
// a package-level function a page's markup calls from an event, its body
// on the server. The call goes to the URL of the page that rendered it, as
// a push's does (pushCalls), its reference signed for the page's route, so
// the app's middleware and the page's guards run before it. Its inputs are
// form data, each by its parameter's name, a struct's by its fields' form
// names, so the same request comes two ways:
//
//   - the runtime's (a Push step, a form with a script): PushHeader names
//     the function, the body is the inputs, the reply is JSON, as a push's;
//   - a plain form's, posted before any script ran (ui.ServerAction): the
//     function named by the ui.ServerField query parameter, the reply a
//     303 back to the page — its address without that parameter — or the
//     error's page.

// serverCall answers a server function's call.
func (a *App) serverCall(w http.ResponseWriter, r *http.Request, s *routeSpec, guards []*layoutSpec, pathNames []string, ref string, plain bool, limit int64) {
	if r.Method != http.MethodPost {
		a.writeError(w, r, &Error{Status: http.StatusMethodNotAllowed, Message: "a server function changes things: send it as a POST"}, plain)
		return
	}
	if limit > 0 && r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.writeError(w, r, errFormTooLarge, plain)
			return
		}
		a.writeError(w, r, BadRequest("the call doesn't parse"), plain)
		return
	}
	form := r.PostForm
	r2 := r.Clone(r.Context())
	q := r2.URL.Query()
	q.Del(ui.ServerField)
	r2.URL.RawQuery = q.Encode()
	r2.Form, r2.PostForm = nil, nil
	rq := a.newRequest(w, r2, s)
	call, err := ui.ParseServerCall(rq.ctx, ref, form)
	if errors.Is(err, ui.ErrPushRef) {
		err = BadRequest("the call names no server function this page calls: reload the page")
	}
	if err == nil {
		_, err = a.loadLayouts(rq, guards, pathNames)
	}
	var res any
	if err == nil {
		end := a.span(rq.ctx, "handler", call.Method())
		res, err = call.Call(rq.ctx, reflect.Value{})
		end()
	}
	var to Redirect
	switch {
	case err == nil && plain:
		back := url.URL{Path: r2.URL.Path, RawQuery: r2.URL.RawQuery}
		http.Redirect(w, r, back.String(), http.StatusSeeOther)
		return
	case err == nil:
		writeJSON(w, http.StatusOK, res)
		return
	case errors.As(err, &to) && plain:
		http.Redirect(w, r, string(to), http.StatusSeeOther)
		return
	case errors.As(err, &to):
		writeJSON(w, http.StatusOK, map[string]any{"redirect": string(to)})
		return
	}
	e := ui.ErrorOf(err)
	if e.Status == 0 {
		e.Status = http.StatusInternalServerError
		if a.dev && e.Message == "error" {
			e.Message = err.Error()
		}
	}
	if e.Status >= 500 {
		log.Printf("web: %d %s %s server function: %v", e.Status, r.Method, r.URL.Path, err)
	}
	if plain {
		a.writeError(w, r, err, true)
		return
	}
	writeJSON(w, e.Status, map[string]any{"error": e})
}
