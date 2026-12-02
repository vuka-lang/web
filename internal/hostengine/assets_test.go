package hostengine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

const logoSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><rect width="1" height="1"/></svg>`

// assetsDir is a host's public directory, beside a secret the mount must
// never reach: a file next to the directory, and a symlink to it inside.
func assetsDir(t *testing.T) (dir string) {
	t.Helper()
	top := t.TempDir()
	dir = filepath.Join(top, "public")
	files := map[string]string{
		"logo.svg":                 logoSVG,
		"app.3f9a1c2b.css":         ".a{color:red}",
		"index.html":               "<p>the public index</p>",
		"items/7":                  "a file under a page route",
		"api/export.csv":           "a file under an endpoint",
		"docs/index.html":          "<p>docs</p>",
		"empty/.keep":              "",
		".env":                     "SECRET=1",
		".git/config":              "SECRET=1",
		".well-known/security.txt": "Contact: mailto:security@example.com",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(top, "secret.txt"), []byte("SECRET=1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(top, "secret.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func assetsManifest(t *testing.T, dir string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["assets"] = dir
	m["endpoints"] = []any{map[string]any{"method": "GET", "path": "/api/export.csv"}}
	b, _ := json.Marshal(m)
	return b
}

// rawGet sends the request line as written — no client cleaning the
// path — and returns the status and body.
func rawGet(t *testing.T, base, target string) (int, string) {
	t.Helper()
	u, _ := url.Parse(base)
	c, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", target, u.Host)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%s: %v", target, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// A manifest's assets end to end over a real socket: served at the root as
// a Go app's static mount serves its files — type, ETag, revalidated or
// immutable by the name — a missing file a 404, no path out of the
// directory, and a page route or endpoint winning over a file at its path.
func TestEngineAssets(t *testing.T) {
	t.Setenv("VUKA_DEV", "")
	t.Setenv("VUKA_ENV", "")
	dir := assetsDir(t)
	h, _ := newEndpointHost(t, func(host.Request) (host.Response, error) {
		return host.Response{Body: strBody(host.BodyText, "from the endpoint")}, nil
	})
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": assetsManifest(t, dir), "caps": []string{"endpoints"}})

	// a file: its type, an ETag, revalidated (its name carries no hash)
	res, body := do(t, "GET", base+"/logo.svg", "", nil)
	etag := res.Header.Get("ETag")
	if res.StatusCode != 200 || body != logoSVG || res.Header.Get("Content-Type") != "image/svg+xml" ||
		res.Header.Get("Cache-Control") != "public, max-age=0, must-revalidate" || etag == "" {
		t.Fatalf("/logo.svg: %d %v %q", res.StatusCode, res.Header, body)
	}
	if res, _ := do(t, "GET", base+"/logo.svg", "", nil, "If-None-Match", etag); res.StatusCode != http.StatusNotModified {
		t.Fatalf("/logo.svg revalidated: %d", res.StatusCode)
	}
	if res, body := do(t, "HEAD", base+"/logo.svg", "", nil); res.StatusCode != 200 || body != "" {
		t.Fatalf("HEAD /logo.svg: %d %q", res.StatusCode, body)
	}
	// a name carrying a content hash: cached for good
	res, body = do(t, "GET", base+"/app.3f9a1c2b.css", "", nil)
	if res.StatusCode != 200 || body != ".a{color:red}" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/css") ||
		res.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("/app.3f9a1c2b.css: %d %v %q", res.StatusCode, res.Header, body)
	}
	// a directory is its index.html, never a listing
	if res, body := do(t, "GET", base+"/docs/", "", nil); res.StatusCode != 200 || body != "<p>docs</p>" {
		t.Fatalf("/docs/: %d %q", res.StatusCode, body)
	}
	if res, _ := do(t, "GET", base+"/empty/", "", nil); res.StatusCode != 404 {
		t.Fatalf("/empty/: %d", res.StatusCode)
	}
	if res, body := do(t, "GET", base+"/.well-known/security.txt", "", nil); res.StatusCode != 200 || !strings.HasPrefix(body, "Contact:") {
		t.Fatalf("/.well-known: %d %q", res.StatusCode, body)
	}

	// a path no file is at
	if res, _ := do(t, "GET", base+"/missing.png", "", nil); res.StatusCode != 404 {
		t.Fatalf("/missing.png: %d", res.StatusCode)
	}

	// nothing outside the directory, nor its dotfiles
	for _, p := range []string{
		"/../secret.txt", "/%2e%2e/secret.txt", "/..%2fsecret.txt", "/%2e%2e%2fsecret.txt",
		"/docs/../../secret.txt", "/..\\secret.txt", "//../secret.txt", "/link.txt",
		"/.env", "/.git/config", "/%2eenv", "/docs/..%2f.env",
	} {
		st, body := rawGet(t, base, p)
		t.Logf("%s → %d", p, st)
		if st == 200 || strings.Contains(body, "SECRET") {
			t.Errorf("%s: %d %q", p, st, body)
		}
	}

	// page routes and endpoints win over a file at their path
	if res, body := do(t, "GET", base+"/", "", nil); res.StatusCode != 200 || strings.Contains(body, "the public index") || !strings.Contains(body, "data-vk-token") {
		t.Fatalf("/: %d %q", res.StatusCode, body)
	}
	if res, body := do(t, "GET", base+"/items/7", "", nil); res.StatusCode != 200 || strings.Contains(body, "a file under") {
		t.Fatalf("/items/7: %d %q", res.StatusCode, body)
	}
	if res, body := do(t, "GET", base+"/api/export.csv", "", nil); res.StatusCode != 200 || body != "from the endpoint" {
		t.Fatalf("/api/export.csv: %d %q", res.StatusCode, body)
	}

	// a file the host changes is served changed: each request reads it
	later := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(filepath.Join(dir, "logo.svg"), []byte("<svg/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(filepath.Join(dir, "logo.svg"), later, later)
	if res, body := do(t, "GET", base+"/logo.svg", "", nil, "If-None-Match", etag); res.StatusCode != 200 || body != "<svg/>" || res.Header.Get("ETag") == etag {
		t.Fatalf("changed /logo.svg: %d %v %q", res.StatusCode, res.Header, body)
	}
	// and one it adds is served
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, body := do(t, "GET", base+"/new.txt", "", nil); res.StatusCode != 200 || body != "new" {
		t.Fatalf("/new.txt: %d %q", res.StatusCode, body)
	}
}

// Without "assets" nothing is served beside the pages.
func TestEngineNoAssets(t *testing.T) {
	h := newTestHost(t)
	base, _, _ := startEngine(t, h, Config{}, json.RawMessage(hosttest.AppManifest))
	if res, _ := do(t, "GET", base+"/logo.svg", "", nil); res.StatusCode != 404 {
		t.Fatalf("/logo.svg: %d", res.StatusCode)
	}
}

// An assets path that isn't there, or isn't a directory, fails the app,
// so ready.
func TestEngineAssetsMissing(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o644)
	for _, dir := range []string{filepath.Join(t.TempDir(), "nope"), file} {
		m := hosttest.App()
		m.Assets = dir
		if _, err := NewApp(m, hosttest.NewFake(hosttest.Behaviors())); err == nil || !strings.Contains(err.Error(), "the manifest's assets") {
			t.Errorf("%s: err %v", dir, err)
		}
	}
}
