package web

import (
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
