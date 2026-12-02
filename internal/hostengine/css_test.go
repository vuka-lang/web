package hostengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// cssApp serves the test app with css as its manifest's "css" ("" none).
func cssApp(t *testing.T, css string) (*httptest.Server, error) {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &raw); err != nil {
		t.Fatal(err)
	}
	if css != "" {
		raw["css"] = css
	}
	b, _ := json.Marshal(raw)
	m, err := host.DecodeManifest(b)
	if err != nil {
		t.Fatal(err)
	}
	app, err := NewApp(m, hosttest.NewFake(hosttest.Behaviors()))
	if err != nil {
		return nil, err
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(func() { srv.Close(); app.Stop(context.Background()) })
	return srv, nil
}

func fetch(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

var cssLink = regexp.MustCompile(`<link rel="stylesheet" href="(/_vuka/app\.css\?v=[^"]+)">`)

// A manifest naming a stylesheet gets it linked from every page and
// served as a built Go app's is: by its content's tag, immutable.
func TestEngineCSS(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	file := filepath.Join(t.TempDir(), "app.css")
	if err := os.WriteFile(file, []byte(".brand{color:#123456}"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := cssApp(t, file)
	if err != nil {
		t.Fatal(err)
	}
	res, html := fetch(t, srv.URL+"/")
	m := cssLink.FindStringSubmatch(html)
	if res.StatusCode != 200 || m == nil {
		t.Fatalf("%d, no stylesheet link:\n%s", res.StatusCode, html)
	}
	if i, j := strings.Index(html, m[0]), strings.Index(html, "</head>"); j < 0 || i > j {
		t.Fatalf("the link isn't in the head:\n%s", html)
	}
	res, css := fetch(t, srv.URL+m[1])
	if res.StatusCode != 200 || css != ".brand{color:#123456}" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") ||
		!strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("%d %q %v", res.StatusCode, css, res.Header)
	}
	if res, _ := fetch(t, srv.URL+"/_vuka/app.css"); res.Header.Get("ETag") == "" {
		t.Fatalf("untagged: no ETag: %v", res.Header)
	}
}

// Without "css" a page links none, and the path isn't served.
func TestEngineNoCSS(t *testing.T) {
	srv, err := cssApp(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, html := fetch(t, srv.URL+"/"); strings.Contains(html, "app.css") {
		t.Fatalf("a stylesheet linked:\n%s", html)
	}
	if res, _ := fetch(t, srv.URL+"/_vuka/app.css"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("/_vuka/app.css: %d", res.StatusCode)
	}
}

// A stylesheet the manifest names but that isn't there fails the app's
// build, outside development.
func TestEngineCSSMissing(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	_, err := cssApp(t, filepath.Join(t.TempDir(), "nope.css"))
	if err == nil || !strings.Contains(err.Error(), "the app's stylesheet") {
		t.Fatalf("err %v", err)
	}
}

// In development the file is re-read as it changes, as vuka run's is: the
// page inlines it and the dev socket swaps it.
func TestEngineCSSDev(t *testing.T) {
	t.Setenv("VUKA_DEV", "1")
	file := filepath.Join(t.TempDir(), "app.css")
	if err := os.WriteFile(file, []byte(".a{color:red}"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := cssApp(t, file)
	if err != nil {
		t.Fatal(err)
	}
	if _, html := fetch(t, srv.URL+"/"); !strings.Contains(html, `<style data-vk-app>.a{color:red}</style>`) ||
		!strings.Contains(html, "/_vuka/app-css.js") {
		t.Fatalf("no inline stylesheet:\n%s", html)
	}
	later := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(file, []byte(".b{color:blue}"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(file, later, later)
	waitFor(t, "the changed stylesheet", func() bool {
		_, css := fetch(t, srv.URL+"/_vuka/app.css")
		return css == ".b{color:blue}"
	})
}
