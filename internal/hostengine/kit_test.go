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
	"testing"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/ui/v2/live/host/hosttest/kitpage"
	"github.com/vuka-lang/vuka/v2/transpile"
	"github.com/vuka-lang/vuka/v2/transpile/hostir"
	"github.com/vuka-lang/web/v2"
)

// rowsMarkup is a host page whose DataTable pages its rows itself, from
// the page's URL: paging is a patch of the address the table keeps, which
// the engine renders again with no call of the host.
const rowsMarkup = `<main>
  <ui.DataTable rows={people} key="people">
    <slot:column header="Name" let={p}>{p.name}</slot:column>
  </ui.DataTable>
</main>`

// kitManifestJSON is the kit fixture (ui's kitpage) at /, and a table of
// rows paged from the URL at /rows, as a host would send them, their IR
// compiled by the vuka compiler against the kit's schema.
func kitManifestJSON(t *testing.T) []byte {
	t.Helper()
	k, err := hostir.DecodeKitSchema(host.KitSchema())
	if err != nil {
		t.Fatal(err)
	}
	transpile.HostKit = k
	defer func() { transpile.HostKit = nil }()
	rows, err := transpile.EmitIR("rows.vuka.html", []byte(rowsMarkup))
	if err != nil {
		t.Fatal(err)
	}
	rowsIR, _ := hostir.Marshal(rows, "")
	anyKind := map[string]any{"kind": "any"}
	str := map[string]any{"kind": "string"}
	m := map[string]any{
		"v": 0, "name": "kit",
		"routes": []any{map[string]any{"path": "/", "component": "Kit"}, map[string]any{"path": "/rows", "component": "Rows"}},
		"components": []any{
			map[string]any{"name": "Kit", "ir": json.RawMessage(kitpage.IR()), "events": kitpage.EventNames(), "state": map[string]any{
				"status": str, "title": str, "count": map[string]any{"kind": "int"}, "note": str, "email": str, "ageError": str,
				"editing": map[string]any{"kind": "bool"}, "page": anyKind}},
			map[string]any{"name": "Rows", "ir": json.RawMessage(rowsIR), "events": []string{}, "state": map[string]any{"people": anyKind}},
		},
	}
	b, _ := json.Marshal(m)
	return b
}

func kitBehaviors() map[string]hosttest.Behavior {
	events := map[string]func(map[string]any, []any) (map[string]any, error){}
	for name, fn := range kitpage.Events {
		events[name] = func(st map[string]any, args []any) (map[string]any, error) { return fn(st, args), nil }
	}
	people := make([]any, len(kitpage.Rows))
	for i, r := range kitpage.Rows {
		people[i] = r
	}
	return map[string]hosttest.Behavior{
		"Kit": {Mount: func(map[string]any, string) (map[string]any, []string, error) { return kitpage.State(), nil, nil }, Events: events},
		"Rows": {Mount: func(map[string]any, string) (map[string]any, []string, error) {
			return map[string]any{"people": people}, nil, nil
		}},
	}
}

// goKitServer serves the fixture's Go page (kit_html.go) as a Go app does.
func goKitServer(t *testing.T) string {
	t.Helper()
	app := web.New(web.Only("none"), web.NoDotEnv(), web.NoTailwind(), web.NoCrons())
	app.Get("/", func(ctx context.Context) (ui.Node, error) {
		return document(&host.Manifest{}, "kit", &ui.ComponentNode{Site: "kit", Props: kitpage.New(), Routed: true}), nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(func() { srv.Close(); app.Stop(context.Background()) })
	return srv.URL
}

var (
	editRe  = regexp.MustCompile(`id="edit" data-vk-on-click="(c\d+:\d+)"`)
	closeRe = regexp.MustCompile(`class="vk-modal__close" aria-label="Close" data-vk-js-click="[^"]*?h&#34;:&#34;(c\d+:\d+)&#34;`)
	page2Re = regexp.MustCompile(`aria-label="Page 2" data-vk-js-click="[^"]*?h&#34;:&#34;(c\d+:\d+)&#34;`)
)

func handler(t *testing.T, re *regexp.Regexp, page string) string {
	t.Helper()
	m := re.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no %s in %s", re, page)
	}
	return html.UnescapeString(m[1])
}

// The ui kit on a host page, end to end over a real socket: the kit
// fixture's markup, compiled once, served by the engine with a Go test
// host speaking the protocol (what any language's host speaks), renders
// byte-identical HTML to the same markup's Go page served by a Go app —
// joined, and after a modal opens and closes and a table pages through
// their callback props, each exactly one host event call. The kit's
// stylesheet is linked and served. A table paging its rows itself from
// the URL — the kit's own event, handled by its Go code — makes no host
// call.
func TestEngineKit(t *testing.T) {
	h := newTestHostOf(t, kitBehaviors())
	base, _, _, res := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(kitManifestJSON(t)), "caps": []string{"kit"}})
	if !slices.Contains(res.Caps, "kit") {
		t.Fatalf("ready's caps: %v", res.Caps)
	}
	goBase := goKitServer(t)

	// the stylesheet: linked before the page's own, served by its tag
	code, page := get(t, base+"/")
	link := regexp.MustCompile(`<link rel="stylesheet" href="(/_vuka/ui\.css\?v=[0-9a-f]+)">`).FindStringSubmatch(page)
	if code != 200 || link == nil || !strings.Contains(page, "</title>"+link[0]) {
		t.Fatalf("GET /: %d, no kit stylesheet in its head: %s", code, page)
	}
	r, err := http.Get(base + link[1])
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 200 || r.Header.Get("Content-Type") != "text/css; charset=utf-8" || !strings.Contains(r.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("the kit stylesheet: %d %v", r.StatusCode, r.Header)
	}
	if _, css := get(t, base+link[1]); css != ui.Styles {
		t.Fatal("the kit stylesheet isn't ui.Styles")
	}
	req, _ := http.NewRequest("GET", base+"/_vuka/ui.css", nil)
	req.Header.Set("If-None-Match", r.Header.Get("ETag"))
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 304 {
		t.Fatalf("revalidated: %v %v", r, err)
	}

	// joined: the Go page's HTML and the host page's are one
	h.Reset()
	hws, hostHTML := join(t, base, "/")
	gws, goHTML := join(t, goBase, "/")
	body := func(s string) string { return s[strings.Index(s, "<body>"):] } // the head: the host page links the kit's stylesheet
	if body(hostHTML) != body(goHTML) {
		t.Fatalf("joined:\nhost %s\ngo   %s", hostHTML, goHTML)
	}
	if len(h.CallsOf("mount")) != 1 {
		t.Fatalf("join: %+v", h.Calls())
	}

	step := func(name string, ev map[string]any, wantEvent string) {
		t.Helper()
		ev["type"] = "event"
		send(t, hws, ev)
		send(t, gws, ev)
		hm, gm := must(t, hws), must(t, gws)
		if hm.Error != "" || gm.Error != "" || len(hm.Updates) != 1 || len(gm.Updates) != 1 {
			t.Fatalf("%s: host %+v, go %+v", name, hm, gm)
		}
		if hm.Updates[0].HTML != gm.Updates[0].HTML {
			t.Fatalf("%s:\nhost %s\ngo   %s", name, hm.Updates[0].HTML, gm.Updates[0].HTML)
		}
		evs := h.CallsOf("event")
		if len(evs) != 1 || evs[0].Event != wantEvent {
			t.Fatalf("%s: host calls %+v", name, h.Calls())
		}
		hostHTML = hm.Updates[0].HTML
		h.Reset()
	}
	step("open", map[string]any{"ref": 2, "target": handler(t, editRe, hostHTML), "event": "click"}, "open")
	if !strings.Contains(hostHTML, `class="vk-modal-root"`) || strings.Contains(hostHTML, `vk-modal-root" style="display:none"`) {
		t.Fatalf("open: the modal isn't shown: %s", hostHTML)
	}
	step("close", map[string]any{"ref": 3, "target": handler(t, closeRe, hostHTML), "event": "click"}, "cancel")
	step("page 2", map[string]any{"ref": 4, "target": handler(t, page2Re, hostHTML), "event": "click", "value": "2"}, "goTo")
	if !strings.Contains(hostHTML, "Person 6") {
		t.Fatalf("page 2: %s", hostHTML)
	}

	// the table paging itself from the URL: a patch the engine renders,
	// no host call
	rws, rowsHTML := join(t, base, "/rows")
	if !strings.Contains(rowsHTML, "Person 10") || strings.Contains(rowsHTML, "Person 11") {
		t.Fatalf("/rows: %s", rowsHTML)
	}
	h.Reset()
	send(t, rws, map[string]any{"type": "navigate", "ref": 2, "url": "/rows?people.page=2", "patch": true})
	m := must(t, rws)
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, "Person 11") {
		t.Fatalf("/rows page 2: %+v", m)
	}
	if calls := h.Calls(); len(calls) != 0 {
		t.Fatalf("the table's own paging called the host: %+v", calls)
	}
	rws.Close(websocket.StatusNormalClosure, "")
}

// A manifest whose templates render no kit node links no kit stylesheet.
func TestEngineNoKit(t *testing.T) {
	srv, err := cssApp(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, page := fetch(t, srv.URL+"/"); strings.Contains(page, "/_vuka/ui.css") {
		t.Fatalf("a page without the kit links its stylesheet: %s", page)
	}
}
