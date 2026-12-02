package hostengine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// epHost is the test app's host serving endpoints too: answer gives each
// request's response, and the requests are recorded.
type epHost struct {
	*hosttest.Fake
	answer func(host.Request) (host.Response, error)

	mu  sync.Mutex
	got []host.Request
}

func (h *epHost) Request(_ context.Context, req host.Request) (host.Response, error) {
	h.mu.Lock()
	h.got = append(h.got, req)
	h.mu.Unlock()
	return h.answer(req)
}

func (h *epHost) requests() []host.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.got)
}

func newEndpointHost(t *testing.T, answer func(host.Request) (host.Response, error)) (*testHost, *epHost) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	eh := &epHost{Fake: hosttest.NewFake(hosttest.Behaviors()), answer: answer}
	h := &testHost{Fake: eh.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(eh))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, eh
}

// endpointManifest is the test app's manifest with endpoints.
func endpointManifest(t *testing.T) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &m); err != nil {
		t.Fatal(err)
	}
	m["endpoints"] = []any{
		map[string]any{"method": "GET", "path": "/api/items/{id}", "params": map[string]any{"id": "int"}},
		map[string]any{"method": "POST", "path": "/api/items"},
		map[string]any{"method": "GET", "path": "/api/export.csv"},
		map[string]any{"method": "DELETE", "path": "/api/items/{id}"},
	}
	b, _ := json.Marshal(m)
	return b
}

func do(t *testing.T, method, url, ctype string, body []byte, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body == nil {
		req.Body = http.NoBody
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func jsonBody(v any) *host.Body {
	b, _ := json.Marshal(v)
	return &host.Body{Kind: host.BodyJSON, Data: b}
}

func strBody(kind host.BodyKind, s string) *host.Body {
	b, _ := json.Marshal(s)
	return &host.Body{Kind: kind, Data: b}
}

// Endpoints end to end over a real unix socket: a host declaring the
// endpoints capability answers each hit's request call; the engine binds
// path parameters, passes the query, the allowlisted headers and the body
// by kind, and writes the response it checked.
func TestEndpointsEndToEnd(t *testing.T) {
	answer := func(req host.Request) (host.Response, error) {
		switch req.Method + " " + req.Endpoint {
		case "GET /api/items/{id}":
			switch req.Params["id"] {
			case float64(404):
				return host.Response{}, &host.Error{Code: "not_found", Message: "no item 404"}
			case float64(422):
				return host.Response{}, &host.Error{Code: "invalid", Message: "q: too short"}
			case float64(500):
				return host.Response{}, &host.Error{Code: "internal", Message: "boom"}
			case float64(1):
				return host.Response{Headers: map[string]string{"Set-Cookie": "a=b"}, Body: jsonBody(1)}, nil
			case float64(2):
				return host.Response{Body: strBody(host.BodyText, strings.Repeat("x", host.MaxEndpointBody+1))}, nil
			}
			return host.Response{Headers: map[string]string{"Cache-Control": "no-store"}, Body: jsonBody(map[string]any{"id": req.Params["id"], "q": req.Query["q"]})}, nil
		case "POST /api/items":
			return host.Response{Status: 201, Headers: map[string]string{"Location": "/api/items/9"}, Body: &host.Body{Kind: req.Body.Kind, Data: req.Body.Data}}, nil
		case "GET /api/export.csv":
			return host.Response{Headers: map[string]string{"Content-Type": "text/csv", "Content-Disposition": `attachment; filename="export.csv"`}, Body: strBody(host.BodyText, "id,name\n1,a\n")}, nil
		case "DELETE /api/items/{id}":
			return host.Response{Status: 204}, nil
		}
		return host.Response{}, &host.Error{Code: "internal", Message: "unexpected " + req.Endpoint}
	}
	h, eh := newEndpointHost(t, answer)
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": endpointManifest(t), "caps": []string{"endpoints"}})
	if !slices.Contains(ready.Caps, "endpoints") {
		t.Fatalf("ready's caps %v", ready.Caps)
	}

	// GET, JSON: the path parameter converted, the query as sent, the
	// allowlisted headers only
	res, body := do(t, "GET", base+"/api/items/7?q=a&q=b", "", nil, "Accept", "application/json", "Cookie", "sid=secret", "Authorization", "Bearer x", "X-Forwarded-For", "1.2.3.4")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" || res.Header.Get("Cache-Control") != "no-store" || body != `{"id":7,"q":["a","b"]}` {
		t.Fatalf("GET: %d %v %s", res.StatusCode, res.Header, body)
	}
	got := eh.requests()
	if len(got) != 1 || got[0].URL != "/api/items/7?q=a&q=b" || got[0].Params["id"] != float64(7) || got[0].Body != nil {
		t.Fatalf("request: %+v", got)
	}
	if hs := got[0].Headers; hs["accept"] != "application/json" || hs["cookie"] != "" || hs["authorization"] != "" || hs["x-forwarded-for"] != "" || hs["user-agent"] == "" {
		t.Fatalf("headers: %v", hs)
	}

	// HEAD on a GET endpoint: the GET, no body
	if res, body := do(t, "HEAD", base+"/api/items/7", "", nil); res.StatusCode != 200 || body != "" {
		t.Fatalf("HEAD: %d %q", res.StatusCode, body)
	}

	// POST: the body by its kind
	for _, tc := range []struct {
		ctype, body string
		kind        host.BodyKind
		data        string
	}{
		{"application/json", `{"name":"a"}`, host.BodyJSON, `{"name":"a"}`},
		{"application/vnd.api+json", `[1]`, host.BodyJSON, `[1]`},
		{"text/plain; charset=utf-8", "héllo", host.BodyText, `"héllo"`},
		{"application/x-www-form-urlencoded", "a=1&b=2", host.BodyText, `"a=1\u0026b=2"`},
		{"application/octet-stream", "\x00\x01\xff", host.BodyBase64, `"AAH/"`},
		{"text/plain", "\xff\xfe", host.BodyBase64, `"//4="`},
	} {
		eh.mu.Lock()
		eh.got = nil
		eh.mu.Unlock()
		res, body := do(t, "POST", base+"/api/items", tc.ctype, []byte(tc.body))
		if res.StatusCode != 201 || res.Header.Get("Location") != "/api/items/9" || body != tc.body {
			t.Fatalf("POST %s: %d %v %q", tc.ctype, res.StatusCode, res.Header, body)
		}
		got := eh.requests()
		if len(got) != 1 || got[0].Body == nil || got[0].Body.Kind != tc.kind || string(got[0].Body.Data) != tc.data || got[0].Headers["content-type"] != tc.ctype {
			t.Fatalf("POST %s: %+v", tc.ctype, got)
		}
	}
	if res, body := do(t, "POST", base+"/api/items", "application/json", []byte(`{"name":`)); res.StatusCode != 400 || !strings.Contains(body, "isn't valid JSON") {
		t.Fatalf("bad JSON: %d %s", res.StatusCode, body)
	}

	// a text response with its own content type; a 204
	if res, body := do(t, "GET", base+"/api/export.csv", "", nil); res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/csv" || !strings.Contains(res.Header.Get("Content-Disposition"), "export.csv") || body != "id,name\n1,a\n" {
		t.Fatalf("csv: %d %v %q", res.StatusCode, res.Header, body)
	}
	if res, body := do(t, "DELETE", base+"/api/items/3", "", nil); res.StatusCode != 204 || body != "" {
		t.Fatalf("DELETE: %d %q", res.StatusCode, body)
	}

	// errors: a bad path parameter (the host not called), the host's codes
	n := len(eh.requests())
	if res, _ := do(t, "GET", base+"/api/items/x", "", nil); res.StatusCode != 404 {
		t.Fatalf("bad id: %d", res.StatusCode)
	}
	if len(eh.requests()) != n {
		t.Fatal("a bad path parameter called the host")
	}
	for id, want := range map[string]int{"404": 404, "422": 422, "500": 500} {
		res, body := do(t, "GET", base+"/api/items/"+id, "", nil, "Accept", "application/json")
		if res.StatusCode != want {
			t.Fatalf("host error %s: %d %s", id, res.StatusCode, body)
		}
		if want == 404 && !strings.Contains(body, "no item 404") || want == 422 && !strings.Contains(body, "q: too short") || want == 500 && strings.Contains(body, "boom") {
			t.Fatalf("host error %s: %s", id, body)
		}
	}
	if res, _ := do(t, "PUT", base+"/api/items", "", nil); res.StatusCode != 405 {
		t.Fatalf("an undeclared method: %d", res.StatusCode)
	}

	// what the engine refuses: a header outside the allowlist, a body over the cap
	for _, id := range []string{"1", "2"} {
		if res, body := do(t, "GET", base+"/api/items/"+id, "", nil); res.StatusCode != 500 || res.Header.Get("Set-Cookie") != "" || strings.Contains(body, "xxxx") {
			t.Fatalf("refused response %s: %d %v %.100s", id, res.StatusCode, res.Header, body)
		}
	}

	// a request body over the cap: 413, the host not called
	n = len(eh.requests())
	if res, _ := do(t, "POST", base+"/api/items", "application/octet-stream", make([]byte, host.MaxEndpointBody+1)); res.StatusCode != 413 {
		t.Fatalf("oversize: %d", res.StatusCode)
	}
	if res, _ := do(t, "POST", base+"/api/items", "application/octet-stream", make([]byte, host.MaxEndpointBody)); res.StatusCode != 201 {
		t.Fatalf("at the cap: %d", res.StatusCode)
	}
	if len(eh.requests()) != n+1 {
		t.Fatal("an oversize body called the host")
	}

	// the pages serve beside the endpoints
	if code, page := get(t, base+"/"); code != 200 || !strings.Contains(page, `<p class="count">0</p>`) {
		t.Fatalf("GET /: %d %s", code, page)
	}
}

// A host that didn't declare the endpoints capability: the engine serves
// its endpoints' routes and answers them 501, never calling the host.
func TestEndpointsWithoutCap(t *testing.T) {
	h, eh := newEndpointHost(t, func(host.Request) (host.Response, error) { return host.Response{Body: jsonBody(1)}, nil })
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": endpointManifest(t)})
	if len(ready.Caps) != 0 {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	res, body := do(t, "GET", base+"/api/items/7", "", nil, "Accept", "application/json")
	if res.StatusCode != 501 || !strings.Contains(body, "serves no endpoints") {
		t.Fatalf("no caps: %d %s", res.StatusCode, body)
	}
	if len(eh.requests()) != 0 {
		t.Fatal("the host was called")
	}
}

func TestParseCapsEndpoints(t *testing.T) {
	c := hostproto.ParseCaps([]string{"endpoints", "update"})
	if !c.Endpoints || !reflect.DeepEqual(c.List(), []string{"update", "endpoints"}) {
		t.Fatalf("%+v %v", c, c.List())
	}
}

// A manifest whose endpoint shadows a page route fails ready.
func TestEndpointShadowingPage(t *testing.T) {
	var m map[string]any
	json.Unmarshal([]byte(hosttest.AppManifest), &m)
	m["endpoints"] = []any{map[string]any{"method": "GET", "path": "/"}}
	b, _ := json.Marshal(m)
	if _, err := manifest(nil, b); err == nil || !strings.Contains(err.Error(), "takes the requests of the page route /") {
		t.Fatalf("%v", err)
	}
}
