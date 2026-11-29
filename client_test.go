package web

import (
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
