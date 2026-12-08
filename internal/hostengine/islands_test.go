package hostengine

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/chrome"
)

// islandsManifest is an app of one page, Board, placing the island
// Counter — its count the page's state, its label a literal, its onPick
// the page's Pick event, a fallback until it mounts — and a button
// sending Inc; its islands built into dir.
func islandsManifest(dir string) json.RawMessage {
	d, _ := json.Marshal(dir)
	return json.RawMessage(`{
	"v": 0, "name": "app",
	"routes": [{"path": "/", "component": "Board"}],
	"components": [{
		"name": "Board",
		"ir": {"s": ["<main><h1>", "</h1>", "<p class=\"picked\">", "</p><button class=\"inc\"", ">inc</button></main>"], "d": [
			{"t": "v", "p": ["title"], "esc": "text"},
			{"t": "island", "name": "Counter", "client": "load", "props": {"count": {"p": ["count"]}, "label": {"lit": "Clicks"}},
			 "events": {"onPick": "Pick"},
			 "fallback": {"s": ["<p class=\"fallback\">Loading…</p>"], "d": []}, "children": null},
			{"t": "v", "p": ["picked"], "esc": "text"},
			{"t": "send", "event": "Inc"}]},
		"state": {"title": {"kind": "string"}, "count": {"kind": "int"}, "picked": {"kind": "any"}},
		"events": ["Inc", "Pick"]
	}],
	"islands": {"dir": ` + string(d) + `}
}`)
}

func islandsHost(t *testing.T) *testHost {
	t.Helper()
	return newTestHostOf(t, map[string]hosttest.Behavior{"Board": {
		Mount: func(map[string]any, string) (map[string]any, []string, error) {
			return map[string]any{"title": "Board", "count": 1}, nil, nil
		},
		Events: map[string]func(map[string]any, []any) (map[string]any, error){
			"Inc": func(st map[string]any, _ []any) (map[string]any, error) {
				st["count"] = st["count"].(float64) + 1
				return st, nil
			},
			"Pick": func(st map[string]any, args []any) (map[string]any, error) {
				b, _ := json.Marshal(args)
				st["picked"] = string(b)
				return st, nil
			},
		},
	}})
}

// counterJS is the Counter island vuka islands builds: it counts its
// mounts and updates, shows its props, and calls onPick when clicked.
func counterJS(version string) string {
	return "// " + strings.Repeat("a chunk large enough to be sent encoded ", 40) + "\n" + `export function mount(el, props) {
	window.__mounts = (window.__mounts || 0) + 1;
	window.__updates = window.__updates || 0;
	const b = document.createElement("button");
	b.className = "island";
	const show = (p) => { b.textContent = "` + version + ` " + p.label + ": " + p.count; };
	show(props);
	let current = props;
	b.addEventListener("click", () => current.onPick({ day: "mon", count: current.count }));
	el.replaceChildren(b);
	return { update(next) { window.__updates++; current = next; show(next); }, unmount() { window.__unmounts = (window.__unmounts || 0) + 1; } };
}
`
}

// builtIslands writes dir as vuka islands builds it: the Counter chunk
// named for its version, its gzip encoding, and the manifest.
func builtIslands(t *testing.T, dir, version string) string {
	t.Helper()
	os.MkdirAll(filepath.Join(dir, "i"), 0o755)
	js := []byte(counterJS(version))
	name := "counter." + version + ".js"
	if err := os.WriteFile(filepath.Join(dir, "i", name), js, 0o644); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Create(filepath.Join(dir, "i", name+".gz"))
	z := gzip.NewWriter(f)
	z.Write(js)
	z.Close()
	f.Close()
	mf := `{"islands":{"Counter":{"name":"Counter","module":"` + name + `","framework":"vanilla"}}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(mf), 0o644); err != nil {
		t.Fatal(err)
	}
	return name
}

var loaderTag = regexp.MustCompile(`<script src="(/_vuka/c/loader\.js\?v=[^"]+)" defer></script>`)

// A page placing an island links the loader, which knows the built
// islands, and renders the island's host element; the chunk is served as
// a built Go app's islands are: immutable, its encodings taken.
func TestEngineIslands(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	dir := t.TempDir()
	chunk := builtIslands(t, dir, "1a2b3c4d")
	h := islandsHost(t)
	base, _, _ := startEngine(t, h, Config{}, islandsManifest(dir))
	code, page := get(t, base+"/")
	if code != 200 {
		t.Fatalf("GET /: %d %s", code, page)
	}
	island := `<vk-island data-vk-s="host:Board#i0" data-vk-island="Counter" data-vk-client="load" data-vk-props="{&#34;count&#34;:1,&#34;label&#34;:&#34;Clicks&#34;,&#34;onPick&#34;:{&#34;$vk&#34;:&#34;fn&#34;,&#34;e&#34;:&#34;onpick&#34;}}" data-vk-on-onpick="`
	if !strings.Contains(page, island) || !strings.Contains(page, `<p class="fallback">Loading…</p></vk-island>`) {
		t.Fatalf("no island:\n%s", page)
	}
	m := loaderTag.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no loader:\n%s", page)
	}
	code, loader := get(t, base+m[1])
	if code != 200 || !strings.Contains(loader, `"i":{"Counter":["/_vuka/i/`+chunk+`",""]}`) || strings.Contains(loader, `"e":true`) {
		t.Fatalf("the loader: %d %.400s", code, loader)
	}
	res, err := http.Get(base + "/_vuka/i/" + chunk)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") ||
		res.Header.Get("Content-Encoding") != "gzip" && !strings.Contains(string(b), "__mounts") {
		t.Fatalf("the chunk: %d %v", res.StatusCode, res.Header)
	}
	req, _ := http.NewRequest("GET", base+"/_vuka/i/"+chunk, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err = http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("the chunk's gzip encoding isn't taken: %v", res.Header)
	}
	if code, _ := get(t, base+"/_vuka/i/nope.js"); code != 404 {
		t.Errorf("a chunk not built: %d", code)
	}
}

// Outside development, islands not built fail ready: no manifest, or one
// without an island a page places.
func TestEngineIslandsNotBuilt(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	for _, c := range []struct {
		name, want string
		build      func(dir string)
	}{
		{"no manifest", "build them with vuka islands", func(string) {}},
		{"no Counter", "the pages place islands", func(dir string) {
			os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"islands":{"Chart":{"name":"Chart","module":"chart.js"}}}`), 0o644)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			c.build(dir)
			h := islandsHost(t)
			done, ended := make(chan error, 1), make(chan struct{})
			go func() {
				done <- Run(t.Context(), Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: nil})
				close(ended)
			}()
			var pc = <-h.conn
			err := pc.Call(t.Context(), "ready", map[string]any{"manifest": islandsManifest(dir)}, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ready: %v", err)
			}
			pc.Close()
			<-ended
		})
	}
}

// In development the directory is followed as vuka run's is: a page
// before the first build says the island isn't built yet, a rebuild's
// manifest is read again (the loader names the new chunk), and chunks are
// revalidated on each request.
func TestEngineIslandsDev(t *testing.T) {
	t.Setenv("VUKA_DEV", "1")
	dir := t.TempDir()
	h := islandsHost(t)
	base, _, _ := startEngine(t, h, Config{Dev: true}, islandsManifest(dir))
	_, page := get(t, base+"/")
	m := loaderTag.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no loader before the first build:\n%s", page)
	}
	if _, loader := get(t, base+"/_vuka/c/loader.js"); !strings.Contains(loader, `"d":true`) {
		t.Fatalf("a development loader: %.300s", loader)
	}
	chunk := builtIslands(t, dir, "00000001")
	waitFor(t, "the first build", func() bool {
		_, loader := get(t, base+"/_vuka/c/loader.js")
		return strings.Contains(loader, chunk)
	})
	res, err := http.Get(base + "/_vuka/i/" + chunk)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("a development chunk: %d %v", res.StatusCode, res.Header)
	}
	later := time.Now().Add(2 * time.Second)
	next := builtIslands(t, dir, "00000002")
	os.Chtimes(filepath.Join(dir, "manifest.json"), later, later)
	waitFor(t, "the rebuild", func() bool {
		_, loader := get(t, base+"/_vuka/c/loader.js")
		return strings.Contains(loader, next)
	})
}

// In a browser, over the engine's real sockets: the island mounts over
// its fallback; the page's event changing its props updates it without
// remounting it; its function prop is the page's Pick, sent with the
// call's argument; and in development a rebuild is served by the running
// engine, the next load mounting the new island.
func TestEngineIslandsBrowser(t *testing.T) {
	t.Setenv("VUKA_DEV", "1")
	dir := t.TempDir()
	builtIslands(t, dir, "00000001")
	h := islandsHost(t)
	base, _, _ := startEngine(t, h, Config{Dev: true}, islandsManifest(dir))
	b := chrome.Launch(t)
	p := b.Open(base + "/")
	p.Wait(`document.querySelector("vk-island button.island") !== null`)
	p.WaitText("vk-island button.island", "00000001 Clicks: 1")
	if p.Text("p.fallback") != "" {
		t.Fatalf("the fallback stays after the island mounted")
	}
	p.Eval(`window.__marker = "kept"`, nil)

	p.Click("button.inc")
	p.WaitText("vk-island button.island", "00000001 Clicks: 2")
	p.Click("button.inc")
	p.WaitText("vk-island button.island", "00000001 Clicks: 3")
	var counts struct{ Mounts, Updates int }
	if err := p.Eval(`({Mounts: window.__mounts, Updates: window.__updates})`, &counts); err != nil {
		t.Fatal(err)
	}
	if counts.Mounts != 1 || counts.Updates != 2 {
		t.Fatalf("mounts %d, updates %d: a props change updates the island, never remounting it", counts.Mounts, counts.Updates)
	}

	p.Click("vk-island button.island")
	p.WaitText("p.picked", `[{"count":3,"day":"mon"}]`)
	evs := h.CallsOf("event")
	if last := evs[len(evs)-1]; last.Event != "Pick" {
		t.Fatalf("the island's call: %+v", last)
	}

	// a rebuild, as vuka run's for a Go app: the open page's loader hears
	// of it (the engine re-reads the directory, never restarting); the
	// island mounted keeps its module until the page loads again, and
	// then mounts the new one
	later := time.Now().Add(2 * time.Second)
	next := builtIslands(t, dir, "00000002")
	os.Chtimes(filepath.Join(dir, "manifest.json"), later, later)
	waitFor(t, "the rebuild in the loader", func() bool {
		_, loader := get(t, base+"/_vuka/c/loader.js")
		return strings.Contains(loader, next)
	})
	p.Eval(`location.reload()`, nil)
	p.Wait(`document.querySelector("vk-island button.island") !== null && window.__marker === undefined`)
	p.WaitText("vk-island button.island", "00000002 Clicks: 1")
	if n := len(h.CallsOf("mount")); n < 2 {
		t.Fatalf("mounts %d", n)
	}
}

// A template component's script is built into the islands directory as a
// Go component's is (a scope of the manifest, its module under c/): the
// page's root carries the scope and its signals, the loader knows the
// module, and the module is served immutable.
func TestEngineComponentScripts(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "c"), 0o755)
	os.WriteFile(filepath.Join(dir, "c", "dialog.4f2a.js"), []byte("export default {mounted(el){window.__mounted=el.dataset.x}}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"scopes":{"components.Dialog":{"name":"components.Dialog","module":"dialog.4f2a.js"}}}`), 0o644)
	d, _ := json.Marshal(dir)
	m := json.RawMessage(`{"v": 0, "name": "app", "routes": [{"path": "/", "component": "Page"}],
	"templates": [{"name": "components.Dialog", "children": false, "params": [{"name": "Show", "kind": "signal"}],
		"ir": {"s": ["<div", ">dialog</div>"], "d": [{"t": "scope", "name": "components.Dialog", "states": ["Show"]}]}}],
	"components": [{"name": "Page", "state": {"open": {"kind": "signal", "initial": false, "sync": true}}, "events": [],
		"ir": {"s": ["<main>", "</main>"], "d": [{"t": "call", "component": "components.Dialog", "args": {"Show": {"sig": ["open"]}}, "children": null}]}}],
	"islands": {"dir": ` + string(d) + `}}`)
	h := newTestHostOf(t, map[string]hosttest.Behavior{"Page": {}})
	base, _, _ := startEngine(t, h, Config{}, m)
	code, page := get(t, base+"/")
	if code != 200 || !strings.Contains(page, `<div data-vk-s="components.Dialog" data-vk-st="{&#34;show&#34;:`) {
		t.Fatalf("GET /: %d\n%s", code, page)
	}
	lm := loaderTag.FindStringSubmatch(page)
	if lm == nil {
		t.Fatalf("no loader:\n%s", page)
	}
	if code, loader := get(t, base+lm[1]); code != 200 || !strings.Contains(loader, `"m":{"components.Dialog":"/_vuka/c/dialog.4f2a.js"}`) {
		t.Fatalf("the loader: %d %.400s", code, loader)
	}
	res, err := http.Get(base + "/_vuka/c/dialog.4f2a.js")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") || !strings.Contains(string(b), "__mounted") {
		t.Fatalf("the module: %d %v %s", res.StatusCode, res.Header, b)
	}
	if code, _ := get(t, base+"/_vuka/c/nope.js"); code != 404 {
		t.Errorf("a module not built: %d", code)
	}
}
