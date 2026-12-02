package hostengine

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Error pages and flash messages (#168) end to end, over the real
// socket.

// messagesManifest: Home at / lists the messages and takes Save (flashes
// "Saved") and Plain (flashes nothing); Other at /other reads no messages
// and takes Go (flashes "Moved"); /private is behind signed_in, which
// redirects to / with a flash; /locked behind never, which refuses. Error
// pages: one for 404, one for every other status. Endpoint POST /save
// flashes "Posted" and answers 303 to /.
const messagesManifest = `{
  "v": 0,
  "name": "shop",
  "errors": [
    {"status": 404, "ir": {"s": ["<main class=\"nf\"><h1>", " ", "</h1><p>", "</p></main>"],
      "d": [{"t": "v", "p": ["status"], "esc": "text"}, {"t": "v", "p": ["statusText"], "esc": "text"}, {"t": "v", "p": ["message"], "esc": "text"}]}},
    {"ir": {"s": ["<main class=\"err\"><h1>", "</h1><p>", "</p></main>"],
      "d": [{"t": "v", "p": ["status"], "esc": "text"}, {"t": "v", "p": ["message"], "esc": "text"}]}}
  ],
  "routes": [
    {"path": "/", "component": "Home"},
    {"path": "/other", "component": "Other"},
    {"path": "/private", "component": "Home", "guards": ["signed_in"]},
    {"path": "/locked", "component": "Home", "guards": ["never"]}
  ],
  "endpoints": [{"method": "POST", "path": "/save"}],
  "components": [
    {"name": "Home", "state": {"n": {"kind": "int"}}, "events": ["Save", "Plain"],
     "ir": {"s": ["<main><ul class=\"msgs\">", "</ul><p class=\"n\">", "</p><button class=\"save\"", ">save</button><button class=\"plain\"", ">plain</button></main>"],
      "d": [
        {"t": "for", "over": ["messages"], "as": "m", "tree": {"s": ["<li class=\"", "\">", "</li>"],
          "d": [{"t": "v", "p": ["m", "level"], "esc": "attr"}, {"t": "v", "p": ["m", "text"], "esc": "text"}]}},
        {"t": "v", "p": ["n"], "esc": "text"},
        {"t": "send", "event": "Save"},
        {"t": "send", "event": "Plain"}
      ]}},
    {"name": "Other", "state": {}, "events": ["Go"],
     "ir": {"s": ["<main class=\"other\"><button class=\"go\"", ">go</button></main>"], "d": [{"t": "send", "event": "Go"}]}}
  ]
}`

// flashHost answers messagesManifest's calls.
type flashHost struct {
	mu    sync.Mutex
	calls []string
}

var (
	_ host.GuardBridge   = (*flashHost)(nil)
	_ host.RequestBridge = (*flashHost)(nil)
)

func (h *flashHost) note(c string) {
	h.mu.Lock()
	h.calls = append(h.calls, c)
	h.mu.Unlock()
}

func (h *flashHost) Mount(_ context.Context, req host.MountRequest) (host.MountResult, error) {
	h.note("mount " + req.Component)
	st := req.State
	if req.Component == "Home" {
		st = map[string]any{"n": 0}
	}
	return host.MountResult{State: st}, nil
}

func (h *flashHost) Event(_ context.Context, req host.EventRequest) (host.StateResult, error) {
	h.note("event " + req.Event)
	st := req.State
	switch req.Event {
	case "Save":
		n, _ := st["n"].(float64)
		st["n"] = n + 1
		return host.StateResult{State: st, Flash: []host.Flash{{Level: "success", Text: "Saved"}}}, nil
	case "Go":
		return host.StateResult{State: st, Flash: []host.Flash{{Level: "info", Text: "Moved"}}}, nil
	}
	return host.StateResult{State: st}, nil
}

func (h *flashHost) Info(_ context.Context, req host.InfoRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (h *flashHost) Unmount(context.Context, host.UnmountRequest) error { return nil }

func (h *flashHost) Guard(_ context.Context, req host.GuardRequest) (host.GuardResult, error) {
	h.note("guard " + req.Guard)
	if req.Guard == "signed_in" {
		return host.GuardResult{Redirect: "/", Flash: []host.Flash{{Level: "warning", Text: "Sign in first"}}}, nil
	}
	return host.GuardResult{Error: &host.Error{Code: "forbidden", Message: "Staff only"}}, nil
}

func (h *flashHost) Request(_ context.Context, req host.Request) (host.Response, error) {
	h.note("request " + req.Method + " " + req.Endpoint)
	return host.Response{Status: http.StatusSeeOther, Headers: map[string]string{"Location": "/"}, Flash: []host.Flash{{Level: "success", Text: "Posted"}}}, nil
}

func startFlashEngine(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	fh := &flashHost{}
	h := &testHost{Fake: hosttest.NewFake(nil), sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, hostproto.Serve(fh))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	caps := []string{"guards", "endpoints", "errors", "flash"}
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": json.RawMessage(messagesManifest), "caps": caps})
	if !reflect.DeepEqual(ready.Caps, []string{"endpoints", "guards", "errors", "flash"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	return base
}

// htmlClient is a client keeping cookies, asking for HTML, following no
// redirect.
func htmlClient(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func browserVisit(t *testing.T, c *http.Client, method, url string, html bool) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if html {
		req.Header.Set("Accept", "text/html")
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", strings.TrimSuffix(url, req.URL.Path))
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// The declared error pages answer a path no route serves and a guard's
// refusal, in the engine's document; without Accept: text/html the
// router's plain 404 stays.
func TestEngineErrorPages(t *testing.T) {
	base := startFlashEngine(t)
	c := htmlClient(t)
	res, body := browserVisit(t, c, "GET", base+"/nope", true)
	if res.StatusCode != 404 || !strings.Contains(body, `<title>404 Not Found</title>`) ||
		!strings.Contains(body, `<body><main class="nf"><h1>404 Not Found</h1><p>not found</p></main></body>`) ||
		res.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("GET /nope: %d %v %s", res.StatusCode, res.Header, body)
	}
	if res, body := browserVisit(t, c, "HEAD", base+"/nope", true); res.StatusCode != 404 || body != "" {
		t.Fatalf("HEAD /nope: %d %s", res.StatusCode, body)
	}
	if res, body := browserVisit(t, c, "GET", base+"/nope", false); res.StatusCode != 404 || strings.Contains(body, "<main") {
		t.Fatalf("GET /nope as a script: %d %s", res.StatusCode, body)
	}
	res, body = browserVisit(t, c, "GET", base+"/locked", true)
	if res.StatusCode != 403 || !strings.Contains(body, `<main class="err"><h1>403</h1><p>Staff only</p></main>`) {
		t.Fatalf("GET /locked: %d %s", res.StatusCode, body)
	}
	// a bad path parameter is the route's 404, through the 404 page; the
	// pages still render
	if res, body := browserVisit(t, c, "GET", base+"/", true); res.StatusCode != 200 || !strings.Contains(body, `<p class="n">0</p>`) {
		t.Fatalf("GET /: %d %s", res.StatusCode, body)
	}
}

// A guard's redirect and an endpoint's response carry a flash over HTTP:
// the page they lead to shows it once — its join too — and the next load
// shows nothing.
func TestEngineFlashOverHTTP(t *testing.T) {
	base := startFlashEngine(t)
	c := htmlClient(t)
	res, _ := browserVisit(t, c, "GET", base+"/private", true)
	if res.StatusCode != 302 || res.Header.Get("Location") != "/" {
		t.Fatalf("GET /private: %d %v", res.StatusCode, res.Header)
	}
	res, body := browserVisit(t, c, "GET", base+"/", true)
	if res.StatusCode != 200 || !strings.Contains(body, `<ul class="msgs"><li class="warning">Sign in first</li></ul>`) {
		t.Fatalf("GET / after the redirect: %d %s", res.StatusCode, body)
	}
	// the page's join renders what its HTTP render showed
	m := tokenRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no token: %s", body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	send(t, ws, map[string]any{"type": "join", "ref": 1})
	if r := must(t, ws); r.Type != live.Render || !strings.Contains(r.HTML, `<li class="warning">Sign in first</li>`) {
		t.Fatalf("join: %+v", r)
	}
	if _, body := browserVisit(t, c, "GET", base+"/", true); strings.Contains(body, "<li") {
		t.Fatalf("GET / again shows the message again: %s", body)
	}

	res, _ = browserVisit(t, c, "POST", base+"/save", true)
	if res.StatusCode != 303 || res.Header.Get("Location") != "/" {
		t.Fatalf("POST /save: %d %v", res.StatusCode, res.Header)
	}
	if _, body := browserVisit(t, c, "GET", base+"/", true); !strings.Contains(body, `<li class="success">Posted</li>`) {
		t.Fatalf("GET / after the post: %s", body)
	}
	if _, body := browserVisit(t, c, "GET", base+"/", true); strings.Contains(body, "<li") {
		t.Fatalf("the post's message shown twice: %s", body)
	}
}

// On a live page an event's flash shows in its render and goes with the
// next event; one flashed on a page that doesn't read the messages
// survives a navigation to one that does, which shows it once; a guard's
// redirect of a navigation carries its flash to the page it lands on.
func TestEngineFlashLive(t *testing.T) {
	base := startFlashEngine(t)
	ws, html := join(t, base, "/")
	id := instanceID(t, html)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Save", "event": "click"})
	m := must(t, ws)
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<li class="success">Saved</li>`) || !strings.Contains(m.Updates[0].HTML, `<p class="n">1</p>`) {
		t.Fatalf("Save: %+v", m)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": id + ":Plain", "event": "click"})
	m = must(t, ws)
	if m.Error != "" || len(m.Updates) != 1 || strings.Contains(m.Updates[0].HTML, "<li") {
		t.Fatalf("Plain: %+v", m)
	}

	ws, html = join(t, base, "/other")
	id = instanceID(t, html)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Go", "event": "click"})
	if m := must(t, ws); m.Error != "" {
		t.Fatalf("Go: %+v", m)
	}
	m = navigateTo(t, ws, 3, "/")
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<li class="info">Moved</li>`) {
		t.Fatalf("navigate to /: %s", js(m))
	}
	// Home's instance, whose next event clears the message
	hid := instanceID(t, m.Updates[0].HTML)
	send(t, ws, map[string]any{"type": "event", "ref": 4, "target": hid + ":Plain", "event": "click"})
	if m := must(t, ws); m.Error != "" || strings.Contains(js(m), "Moved") {
		t.Fatalf("Plain after the navigation: %s", js(m))
	}

	// a navigation a guard redirects lands with its flash
	m = navigateTo(t, ws, 5, "/private")
	if m.Type != live.Redirect || m.URL != "/" {
		t.Fatalf("navigate to /private: %+v", m)
	}
	m = navigateTo(t, ws, 6, "/")
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<li class="warning">Sign in first</li>`) {
		t.Fatalf("navigate to / after the redirect: %s", js(m))
	}
}
