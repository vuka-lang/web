package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/uigen"
	"github.com/vuka-lang/web/v2/internal/testenv"
)

// The runtime's client components (@ui.Client), in node over a small DOM.
func TestLiveJSClient(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	out, err := exec.Command(node, "testdata/livejs/client.js", "live.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

// The runtime's client frames: branches, keyed ranges, identity across a
// patch and a resume, late effects and the dev verifier, in node.
func TestLiveJSClientFrames(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	out, err := exec.Command(node, "testdata/livejs/clientframes.js", "live.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

// A client component's keyed reorders: the browser's own, by the longest
// run in order, and the server's steps.
func TestLiveJSReorder(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	out, err := exec.Command(node, "testdata/livejs/reorder.js", "live.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

type clientBoard struct {
	Rows []clientRow `json:"rows"`
	open ui.State[bool]
}

type clientRow struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

var clientBoardProgram = uigen.ClientProgram(`{"v":1,"p":["rows"],"st":["open"],"s":[["for",["p","rows"],null,"r#0",{"tpl":0,"h":[["h",[".",["l","r#0"],"id",0]],["h",[".",["l","r#0"],"id",0]],["h",[".",["l","r#0"],"name",""]]]}]]}`,
	`<li key={uigen.ClientHole(0, r.ID)} data-vk-key={uigen.ClientHole(1, r.ID)}>{uigen.ClientHole(2, r.Name)}</li>`).View(func(in *uigen.ClientInputs) ui.Node {
	c := new(clientBoard)
	uigen.ClientProps(in, c)
	uigen.ClientSetState(in, "open", &c.open)
	return c
})

func (b *clientBoard) Render(ctx context.Context, w io.Writer) error {
	uigen.States(b)
	var lis []ui.Node
	for _, r := range b.Rows {
		lis = append(lis, ui.HTML(`<li key={uigen.ClientHole(0, r.ID)} data-vk-key={uigen.ClientHole(1, r.ID)}>{uigen.ClientHole(2, r.Name)}</li>`, uigen.ClientHole(0, r.ID), uigen.ClientHole(1, r.ID), uigen.ClientHole(2, r.Name)))
	}
	m := uigen.ClientMount(clientBoardProgram, b.Rows, b.open)
	return ui.HTML(`<ul data-vk-c={m}>{uigen.ClientFrame(0, lis)}</ul>`, m, uigen.ClientFrame(0, lis)).Render(ctx, w)
}

// A development app renders a client component for the dev verifier: the
// inputs the browser posts to its program's URL. A program's frames are
// served compiled: each template's statics and dynamics.
func TestClientRender(t *testing.T) {
	html, err := ui.String(t.Context(), &clientBoard{Rows: []clientRow{{1, "Ann"}}})
	if err != nil {
		t.Fatal(err)
	}
	hash := html[strings.Index(html, "&#34;c&#34;:&#34;")+len("&#34;c&#34;:&#34;"):]
	hash = hash[:strings.Index(hash, "&#34;")]
	if !strings.Contains(html, `<!--vk-c:0--><li data-vk-key="1">Ann</li><!--/vk-c-->`) {
		t.Errorf("render: %s", html)
	}
	srv := httptest.NewServer(New(Only("none")).Get("/", func() ui.Node { return ui.Text("") }).Handler())
	defer srv.Close()
	res, err := http.Post(srv.URL+"/_vuka/p/"+hash+".json", "application/json", strings.NewReader(`{"p":{"rows":[{"id":2,"name":"Bo"},{"id":3,"name":"<x>"}]},"st":{"open":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), `<!--vk-c:0--><li data-vk-key="2">Bo</li><li data-vk-key="3">&lt;x&gt;</li><!--/vk-c-->`) {
		t.Errorf("render: %d %s", res.StatusCode, b)
	}
	res, _ = http.Get(srv.URL + "/_vuka/p/" + hash + ".json")
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if want := `{"d":[null,["a","data-vk-key",[".",["l","r#0"],"id",0]],["t",[".",["l","r#0"],"name",""]]],"s":["\u003cli","","\u003e","\u003c/li\u003e"]}`; !strings.Contains(string(b), want) {
		t.Errorf("program: %s\nwant %s", b, want)
	}
	if res, _ := http.Post(srv.URL+"/_vuka/p/nope.json", "application/json", strings.NewReader(`{}`)); res.StatusCode != 404 {
		t.Errorf("unknown program: %d", res.StatusCode)
	}
}

func clientMoney(cents int) string { return "$" + strings.Repeat("1", cents) }

var _ = ui.RegisterHelper(clientMoney, `(c) => "$" + "1".repeat(c)`)

// A client component's program is served by its hash, and the helpers'
// twins by their tag, each cached for good; another name is a 404.
func TestClientAssets(t *testing.T) {
	const src = `{"v":1,"p":["N"],"h":["github.com/vuka-lang/web/v2.clientMoney"],"s":[["x",["call","github.com/vuka-lang/web/v2.clientMoney",["p","N"]]]]}`
	p := uigen.ClientProgram(src)
	html, err := ui.String(t.Context(), ui.HTML(`<p data-vk-c={uigen.ClientMount(p, 2)}>{uigen.ClientSpot(0, clientMoney(2))}</p>`, uigen.ClientMount(p, 2), uigen.ClientSpot(0, clientMoney(2))))
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := ui.ClientHelpers()
	srv := httptest.NewServer(New(Only("none")).Get("/", func() ui.Node { return ui.Text("") }).Handler())
	defer srv.Close()
	get := func(path string) (int, string, http.Header) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b), res.Header
	}
	hash := html[strings.Index(html, "&#34;c&#34;:&#34;")+len("&#34;c&#34;:&#34;"):]
	hash = hash[:strings.Index(hash, "&#34;")]
	if code, body, h := get("/_vuka/p/" + hash + ".json"); code != 200 || body != src || !strings.Contains(h.Get("Cache-Control"), "immutable") {
		t.Errorf("program: %d %q %v", code, body, h)
	}
	if !strings.Contains(html, "&#34;h&#34;:&#34;"+tag+"&#34;") {
		t.Errorf("no helpers' tag %s in %s", tag, html)
	}
	if code, body, _ := get("/_vuka/h/" + tag + ".js"); code != 200 || !strings.Contains(body, `vuka.helper("github.com/vuka-lang/web/v2.clientMoney", (c) => "$" + "1".repeat(c));`) {
		t.Errorf("helpers: %d %q", code, body)
	}
	for _, path := range []string{"/_vuka/p/nope.json", "/_vuka/p/" + hash, "/_vuka/h/" + tag + "x.js", "/_vuka/p/..%2fx.json"} {
		if code, _, _ := get(path); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
}
