package web

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/vuka-lang/ui/v2"
)

// A client component's (@ui.Client) program and its helpers' twins: data
// the runtime loads by hash, at /_vuka/p/<hash>.json, and a script
// registering each twin, at /_vuka/h/<tag>.js — both named for their
// content, so cached for good.
const (
	programPrefix = livePrefix + "p/"
	helpersPrefix = livePrefix + "h/"
)

var assetHash = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (a *App) routeClient() {
	a.router.Handle(http.MethodGet, programPrefix+"{name}", http.HandlerFunc(serveProgram))
	a.router.Handle(http.MethodGet, helpersPrefix+"{name}", http.HandlerFunc(serveHelpers))
	if a.dev || testBinary {
		a.router.Handle(http.MethodPost, programPrefix+"{name}", http.HandlerFunc(serveClientRender))
	}
}

// serveClientRender is the dev verifier's (live.js verifyClient): the
// component of a program rendered on the server with the inputs the
// browser posts, {"p": props, "st": {state: value}}, to compare with what
// the browser rendered. A development app's only.
func serveClientRender(w http.ResponseWriter, r *http.Request) {
	hash, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, programPrefix), ".json")
	var in struct {
		P  json.RawMessage            `json:"p"`
		St map[string]json.RawMessage `json:"st"`
	}
	if !ok || !assetHash.MatchString(hash) || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in) != nil {
		http.NotFound(w, r)
		return
	}
	html, found, err := ui.ClientRender(r.Context(), hash, in.P, in.St)
	switch {
	case !found:
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, html)
	}
}

func serveProgram(w http.ResponseWriter, r *http.Request) {
	hash, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, programPrefix), ".json")
	src, found := ui.ClientProgram(hash)
	if !ok || !assetHash.MatchString(hash) || !found {
		http.NotFound(w, r)
		return
	}
	serveFixed(w, r, "application/json", hash, true, src)
}

func serveHelpers(w http.ResponseWriter, r *http.Request) {
	tag, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, helpersPrefix), ".js")
	have, js := ui.ClientHelpers()
	if !ok || tag != have || len(js) == 0 {
		http.NotFound(w, r)
		return
	}
	serveFixed(w, r, "text/javascript; charset=utf-8", tag, true, js)
}
