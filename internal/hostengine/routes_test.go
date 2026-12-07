package hostengine

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2"
)

// Named routes (#189): a host page's links by name are the URLs a Go
// page's route(…) writes for the same values — at the root and under a
// mount prefix — and each call the engine makes for a request carries
// that prefix as base.

// linkCase is a link both pages write: Go's arguments, and the host's url
// expression reading the same values from its state.
type linkCase struct {
	name   string
	goArgs []any
	host   string
	path   bool // routePath
}

var linkCases = []linkCase{
	{"orders", nil, `{"url":"orders"}`, false},
	{"home", nil, `{"url":"home"}`, false},
	{"orders.order", []any{int64(7)}, `{"url":"orders.order","args":[{"p":["id"]}]}`, false},
	{"orders.order", []any{int64(1234567)}, `{"url":"orders.order","args":[{"lit":1234567}]}`, false},
	{"orders.order", []any{"a b/ç?#"}, `{"url":"orders.order","args":[{"p":["code"]}]}`, false},
	{"orders.order", []any{int64(8), web.RouteQuery{"tab": "a b&c", "page": 2, "q": "", "n": 0, "on": true, "off": false, "tags": []string{"x", "y"}, "f": 2.5}},
		`{"url":"orders.order","args":[{"op":"+","args":[{"p":["id"]},{"lit":1}]}],"query":{"tab":{"lit":"a b&c"},"page":{"lit":2},"q":{"lit":""},"n":{"lit":0},"on":{"lit":true},"off":{"lit":false},"tags":{"p":["tags"]},"f":{"p":["f"]}}}`, false},
	{"orders.order", []any{int64(7)}, `{"url":"orders.order","args":[{"p":["id"]}],"path":true}`, true},
	{"api.export", nil, `{"url":"api.export"}`, false},
}

// linkManifest is the host app: routes /, /orders, /orders/{order} and an
// endpoint, and a page at /links writing linkCases' links as hrefs.
func linkManifest(t *testing.T) *host.Manifest {
	t.Helper()
	s := []string{"<main>"}
	var d []json.RawMessage
	for _, c := range linkCases {
		s[len(s)-1] += "<a"
		d = append(d, json.RawMessage(`{"t":"attr","name":"href","x":`+c.host+`}`))
		s = append(s, "></a>")
	}
	s[len(s)-1] += "</main>"
	ir, _ := json.Marshal(map[string]any{"s": s, "d": d})
	qs := `"tab":{"kind":"string","url":"tab"},"page":{"kind":"int","url":"page"},"q":{"kind":"string","url":"q"},"n":{"kind":"int","url":"n"},"on":{"kind":"bool","url":"on"},"off":{"kind":"bool","url":"off"},"tags":{"kind":"any","url":"tags"},"f":{"kind":"float","url":"f"}`
	m, err := host.DecodeManifest([]byte(`{"v":0,"name":"links",
		"routes":[{"path":"/links","component":"Links"},{"path":"/orders","component":"Empty"},{"path":"/orders/{order}","component":"Order"},{"path":"/","component":"Empty","name":"home"}],
		"endpoints":[{"method":"GET","path":"/api/export"}],
		"components":[
			{"name":"Links","ir":` + string(ir) + `,"state":{"id":{"kind":"int"},"code":{"kind":"string"},"tags":{"kind":"any"},"f":{"kind":"float"}},"events":[]},
			{"name":"Order","ir":{"s":["o"],"d":[]},"state":{"order":{"kind":"int","url":"order"},` + qs + `},"events":[]},
			{"name":"Empty","ir":{"s":["e"],"d":[]},"state":{},"events":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// baseHost records the base each call carries.
type baseHost struct {
	*hosttest.Fake
	mu    sync.Mutex
	bases []string
}

func (h *baseHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	h.mu.Lock()
	h.bases = append(h.bases, "mount "+req.Base)
	h.mu.Unlock()
	return h.Fake.Mount(ctx, req)
}

func (h *baseHost) Request(_ context.Context, req host.Request) (host.Response, error) {
	h.mu.Lock()
	h.bases = append(h.bases, "request "+req.Base)
	h.mu.Unlock()
	return host.Response{Status: 204}, nil
}

var hrefRe = regexp.MustCompile(`href="([^"]*)"`)

func hrefs(t *testing.T, page string) []string {
	t.Helper()
	var out []string
	for _, m := range hrefRe.FindAllStringSubmatch(page, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	return out
}

// goLinksServer is the Go app: the same routes, named alike, and a page
// at /links writing linkCases' links as route(…) and routePath(…) compile.
func goLinksServer(t *testing.T, prefix string) string {
	t.Helper()
	app := web.New(web.Only("none"), web.NoDotEnv(), web.NoTailwind(), web.NoCrons())
	ok := func() string { return "ok" }
	app.Get("/orders", ok, web.RouteName("orders"))
	app.Get("/orders/{order}", ok, web.RouteName("orders.order"))
	app.Get("/", ok, web.RouteName("home"))
	app.Get("/api/export", ok, web.RouteName("api.export"))
	app.Get("/links", func(ctx context.Context) ui.Node {
		var as []ui.Node
		for _, c := range linkCases {
			u := web.RouteURL(ctx, c.name, c.goArgs...)
			if c.path {
				u = web.RoutePath(ctx, c.name, c.goArgs...)
			}
			as = append(as, ui.El("a", []ui.Attr{{Name: "href", Value: u}}))
		}
		return ui.El("main", nil, as...)
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mounted(prefix, app.Handler()))
	t.Cleanup(func() { srv.Close(); app.Stop(context.Background()) })
	return srv.URL + prefix
}

func mounted(prefix string, h http.Handler) http.Handler {
	if prefix == "" {
		return h
	}
	return http.StripPrefix(prefix, h)
}

func TestRouteLinksMatchGo(t *testing.T) {
	for _, prefix := range []string{"", "/gw"} {
		bh := &baseHost{Fake: hosttest.NewFake(map[string]hosttest.Behavior{"Links": {
			Mount: func(map[string]any, string) (map[string]any, []string, error) {
				return map[string]any{"id": 7, "code": "a b/ç?#", "tags": []any{"x", "y"}, "f": 2.5}, nil, nil
			},
		}})}
		app, err := NewApp(linkManifest(t), bh)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(mounted(prefix, app.Handler()))
		t.Cleanup(func() { srv.Close(); app.Stop(context.Background()) })
		code, hostPage := get(t, srv.URL+prefix+"/links")
		if code != 200 {
			t.Fatalf("%q: host page %d: %s", prefix, code, hostPage)
		}
		_, goPage := get(t, goLinksServer(t, prefix)+"/links")
		got, want := hrefs(t, hostPage), hrefs(t, goPage)
		if !slices.Equal(got, want) || len(want) != len(linkCases) {
			t.Errorf("under %q:\n  host %q\n  go   %q", prefix, got, want)
		}
		if prefix == "/gw" && (len(got) < 3 || got[2] != "/gw/orders/7") {
			t.Errorf("under /gw: %q, want /gw/orders/7 third", got)
		}
		get(t, srv.URL+prefix+"/api/export")
		bh.mu.Lock()
		bases := slices.Clone(bh.bases)
		bh.mu.Unlock()
		if want := []string{"mount " + prefix, "request " + prefix}; !slices.Equal(bases, want) {
			t.Errorf("under %q: bases %q, want %q", prefix, bases, want)
		}
	}
}

// A manifest whose links or names don't hold fails before the app serves.
func TestRouteNamesFailReady(t *testing.T) {
	_, err := host.DecodeManifest([]byte(`{"v":0,"name":"a","routes":[{"path":"/orders","component":"C"}],"components":[{"name":"C","ir":{"s":["<a","></a>"],"d":[{"t":"attr","name":"href","x":{"url":"order"}}]},"state":{},"events":[]}]}`))
	if err == nil || !strings.Contains(err.Error(), `no route is named so, did you mean orders?`) {
		t.Errorf("an unknown name: %v", err)
	}
	_, err = host.DecodeManifest([]byte(`{"v":0,"name":"a","routes":[{"path":"/a","component":"C","name":"x"},{"path":"/b","component":"C","name":"x"}],"components":[{"name":"C","ir":{"s":["c"],"d":[]},"state":{},"events":[]}]}`))
	if err == nil || !strings.Contains(err.Error(), `the route name "x" is /a's`) {
		t.Errorf("a name twice: %v", err)
	}
}

// External routes (the host's own, outside the manifest) are link targets:
// the engine writes their paths, under a mount prefix as it does a route's,
// and serves nothing there.
func TestExternalRouteLinks(t *testing.T) {
	m, err := host.DecodeManifest([]byte(`{"v":0,"name":"ext",
		"external":[{"name":"login","path":"/login"},{"name":"users.show","path":"/users/{user}"}],
		"routes":[{"path":"/links","component":"Links"}],
		"components":[{"name":"Links","ir":{"s":["<a","></a><a","></a>"],"d":[
			{"t":"attr","name":"href","x":{"url":"login"}},
			{"t":"attr","name":"href","x":{"url":"users.show","args":[{"lit":7}]}}]},"state":{},"events":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(m, hosttest.NewFake(map[string]hosttest.Behavior{"Links": {
		Mount: func(map[string]any, string) (map[string]any, []string, error) { return map[string]any{}, nil, nil },
	}}))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(mounted("/gw", app.Handler()))
	t.Cleanup(func() { srv.Close(); app.Stop(context.Background()) })
	code, page := get(t, srv.URL+"/gw/links")
	if got := hrefs(t, page); code != 200 || !slices.Equal(got, []string{"/gw/login", "/gw/users/7"}) {
		t.Errorf("%d %q", code, got)
	}
	if code, _ := get(t, srv.URL+"/gw/login"); code != 404 {
		t.Errorf("an external path is served: %d", code)
	}
	_, err = host.DecodeManifest([]byte(`{"v":0,"name":"a","external":[{"name":"login","path":"/login"}],"routes":[{"path":"/","component":"C"}],"components":[{"name":"C","ir":{"s":["<a","></a>"],"d":[{"t":"attr","name":"href","x":{"url":"nope"}}]},"state":{},"events":[]}]}`))
	if err == nil || !strings.Contains(err.Error(), "no route is named") {
		t.Errorf("an unknown name: %v", err)
	}
}
