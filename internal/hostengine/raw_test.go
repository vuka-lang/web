package hostengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// rawExtra is the raw test app's additions: a page and an endpoint under
// the raw prefix, a longer prefix inside it, and a CORS prefix over it.
func rawExtra(t *testing.T, extra map[string]any) json.RawMessage {
	t.Helper()
	var m map[string]any
	json.Unmarshal(streamManifest(t, nil), &m)
	m["routes"] = append(m["routes"].([]any), map[string]any{"path": "/hooks/status", "component": "Counter"})
	m["endpoints"] = []any{map[string]any{"method": "POST", "path": "/hooks/ping"}}
	m["raw"] = []any{map[string]any{"prefix": "/hooks/"}, map[string]any{"prefix": "/hooks/text"}}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

// readAll reads a raw request's body over read_body, a chunk at a time.
func readAll(c *hostproto.Conn, req string, max int) ([]byte, int, error) {
	var out []byte
	reads := 0
	for {
		var r host.ReadBodyResult
		if err := c.Call(context.Background(), "read_body", host.ReadBodyRequest{Req: req, Max: max}, &r); err != nil {
			return out, reads, err
		}
		reads++
		b, _ := base64.StdEncoding.DecodeString(r.Data)
		if len(b) > max {
			return out, reads, errors.New("a read over its max")
		}
		out = append(out, b...)
		if r.EOF {
			return out, reads, nil
		}
	}
}

// echoBody is a producer streaming a raw request's body back as it reads
// it.
func echoBody(c *hostproto.Conn, req string) producer {
	done := false
	return func(context.Context) ([]byte, bool, error) {
		if done {
			return nil, false, nil
		}
		var r host.ReadBodyResult
		if err := c.Call(context.Background(), "read_body", host.ReadBodyRequest{Req: req}, &r); err != nil {
			return nil, false, err
		}
		b, _ := base64.StdEncoding.DecodeString(r.Data)
		done = r.EOF
		return b, true, nil
	}
}

// A raw prefix's requests round-trip: any method, every header but the
// cookies and the hop-by-hop ones, the body read in chunks however
// large (sent with a length or chunked) and streamed back.
func TestRawEcho(t *testing.T) {
	h := newSHost(t, rawExtra(t, nil), "endpoints", "stream", "raw", "session")
	var mu sync.Mutex
	var got []host.RawRequest
	h.onRaw = func(_ int, c *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer) {
		mu.Lock()
		got = append(got, req)
		mu.Unlock()
		hdr := map[string]host.HeaderValues{"X-Method": {req.Method}, "X-Sig": {req.Headers["x-sig"]}, "Set-Cookie": {"a=1", "b=2"}}
		if ct := req.Headers["content-type"]; ct != "" {
			hdr["Content-Type"] = host.HeaderValues{ct}
		}
		if req.Body == nil {
			return host.RawResponse{Status: 200, Headers: hdr}, nil
		}
		return host.RawResponse{Status: 200, Headers: hdr, Stream: true}, echoBody(c, req.Req)
	}
	base := startSEngine(t, h, Config{})
	big := make([]byte, 5<<20+7)
	rand.Read(big)
	for _, tc := range []struct {
		method string
		body   []byte
		chunk  bool // sent chunked: no length
	}{
		{"POST", []byte(`{"ref":"main"}`), false},
		{"PUT", big, false},
		{"PATCH", big, true},
		{"PROPFIND", []byte("<propfind/>"), false},
		{"DELETE", nil, false},
	} {
		var body io.Reader = bytes.NewReader(tc.body)
		if tc.chunk {
			body = io.MultiReader(body) // no length: chunked
		}
		req, _ := http.NewRequest(tc.method, base+"/hooks/git/push?x=1&x=2", body)
		if tc.body == nil {
			req.Body = http.NoBody
		}
		req.Header.Set("Content-Type", "application/x-test")
		req.Header.Set("X-Sig", "sha256=ab")
		req.Header.Set("Authorization", "Basic dTpw")
		req.Header.Set("Cookie", "vk=secret")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != 200 || !bytes.Equal(b, tc.body) {
			t.Fatalf("%s: %d, %d bytes back of %d: %v", tc.method, res.StatusCode, len(b), len(tc.body), err)
		}
		if res.Header.Get("X-Method") != tc.method || res.Header.Get("X-Sig") != "sha256=ab" || !strings.Contains(strings.Join(res.Header.Values("Set-Cookie"), "|"), "a=1|b=2") {
			t.Fatalf("%s: headers %v", tc.method, res.Header)
		}
		if tc.body != nil && res.Header.Get("Content-Type") != "application/x-test" {
			t.Fatalf("%s: Content-Type %q", tc.method, res.Header.Get("Content-Type"))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	first := got[0]
	if first.Prefix != "/hooks/" || first.Path != "/hooks/git/push" || first.URL != "/hooks/git/push?x=1&x=2" || strings.Join(first.Query["x"], ",") != "1,2" ||
		first.Remote != "127.0.0.1" || first.Req == "" || first.Body == nil || first.Body.Length != int64(len(`{"ref":"main"}`)) {
		t.Fatalf("request_raw: %+v", first)
	}
	if first.Headers["authorization"] != "Basic dTpw" || first.Headers["x-sig"] != "sha256=ab" || first.Headers["cookie"] != "" || first.Headers["host"] == "" {
		t.Fatalf("headers: %v", first.Headers)
	}
	if first.Visitor == nil {
		t.Fatal("no visitor with the session cap")
	}
	if got[2].Body == nil || got[2].Body.Length != -1 {
		t.Fatalf("a chunked body's length: %+v", got[2].Body)
	}
	if got[4].Body != nil {
		t.Fatalf("a DELETE without a body: %+v", got[4].Body)
	}
}

// The engine's routes win: a page's GET and an endpoint keep their paths
// under the prefix, the engine's own /_vuka routes are never the host's,
// a method the page doesn't take on its path is (the engine's page
// answers GET, HEAD and its forms' POST), and the longest prefix takes a
// path.
func TestRawRoutesWin(t *testing.T) {
	h := newSHost(t, rawExtra(t, map[string]any{"raw": []any{map[string]any{"prefix": "/"}, map[string]any{"prefix": "/hooks/"}, map[string]any{"prefix": "/hooks/text"}}}), "endpoints", "stream", "raw")
	h.onRequest = func(_ int, req host.Request) (host.Response, producer) {
		return host.Response{Body: jsonBody(map[string]any{"endpoint": true})}, nil
	}
	h.onRaw = func(_ int, _ *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer) {
		return host.RawResponse{Body: strBody(host.BodyText, req.Prefix+" "+req.Method+" "+req.Path)}, nil
	}
	base := startSEngine(t, h, Config{})
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/hooks/status", `<p class="count">0</p>`},
		{"POST", "/hooks/ping", `{"endpoint":true}`},
		{"PUT", "/hooks/status", "/hooks/ PUT /hooks/status"},
		{"GET", "/hooks/text/x", "/hooks/text GET /hooks/text/x"},
		{"GET", "/hooks", "/hooks/ GET /hooks"},
		{"GET", "/elsewhere", "/ GET /elsewhere"},
		{"GET", "/", `<p class="count">0</p>`},
		{"GET", "/_vuka/live.js", "function"},
		{"GET", "/_vuka/nothing", "404 page not found"},
	} {
		req, _ := http.NewRequest(tc.method, base+tc.path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if !strings.Contains(string(b), tc.want) {
			t.Fatalf("%s %s: %d %.200s, want %q", tc.method, tc.path, res.StatusCode, b, tc.want)
		}
	}
}

// What a raw prefix's request and answer may not be: a body over the
// app's max_body (refused before the call by its length, and a read
// passing it chunked is too_large, 413), a cross-site write, a
// hop-by-hop header or the engine's session cookie in an answer.
func TestRawRefusals(t *testing.T) {
	h := newSHost(t, rawExtra(t, nil), "endpoints", "stream", "raw", "session")
	var calls sync.Map
	var answer func(c *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer)
	h.onRaw = func(_ int, c *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer) {
		calls.Store(req.Path, true)
		return answer(c, req)
	}
	base := startSEngine(t, h, Config{MaxBody: 1 << 20})
	answer = func(c *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer) {
		_, _, err := readAll(c, req.Req, 64<<10)
		var he *host.Error
		if errors.As(err, &he) && he.Code == "too_large" {
			return host.RawResponse{Status: 413, Body: strBody(host.BodyText, "too large")}, nil
		}
		return host.RawResponse{}, nil
	}
	over := bytes.Repeat([]byte("z"), 1<<20+1)
	if res, _ := do(t, "POST", base+"/hooks/len", "application/octet-stream", over); res.StatusCode != 413 {
		t.Fatalf("over max_body by its length: %d", res.StatusCode)
	}
	if _, ok := calls.Load("/hooks/len"); ok {
		t.Fatal("the host was called for a body over max_body")
	}
	req, _ := http.NewRequest("POST", base+"/hooks/chunked", io.MultiReader(bytes.NewReader(over)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Fatalf("over max_body, chunked: %d", res.StatusCode)
	}
	if res, _ := do(t, "POST", base+"/hooks/x", "text/plain", []byte("x"), "Origin", "https://elsewhere.example", "Sec-Fetch-Site", "cross-site"); res.StatusCode != 403 {
		t.Fatalf("a cross-site write: %d", res.StatusCode)
	}
	for name, r := range map[string]host.RawResponse{
		"hop-by-hop":     {Headers: map[string]host.HeaderValues{"Connection": {"close"}}},
		"session cookie": {Headers: map[string]host.HeaderValues{"Set-Cookie": {VisitorCookie + "=forged"}}},
		"length":         {Headers: map[string]host.HeaderValues{"Content-Length": {"3"}}, Body: strBody(host.BodyText, "abc")},
		"bad name":       {Headers: map[string]host.HeaderValues{"bad name": {"x"}}},
		"status":         {Status: 99},
	} {
		r := r
		answer = func(*hostproto.Conn, host.RawRequest) (host.RawResponse, producer) { return r, nil }
		if res, _ := do(t, "GET", base+"/hooks/x", "", nil); res.StatusCode != 500 {
			t.Fatalf("%s: %d", name, res.StatusCode)
		}
	}
	h.rawErr = func(host.RawRequest) error { return &host.Error{Code: "too_large", Message: "no"} }
	if res, _ := do(t, "GET", base+"/hooks/x", "", nil); res.StatusCode != 413 {
		t.Fatalf("a too_large err: %d", res.StatusCode)
	}
	// read_body outside the request: gone
	err = h.conn(0).Call(context.Background(), "read_body", host.ReadBodyRequest{Req: "r1"}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "gone" {
		t.Fatalf("read_body after the request: %v", err)
	}
}

// Raw prefixes compose with an API's CORS and token-only: a preflight
// answered by the engine, the origin allowed on the answer, a token-only
// request's cookies taken off.
func TestRawAPI(t *testing.T) {
	h := newSHost(t, rawExtra(t, map[string]any{"api": []any{
		map[string]any{"prefix": "/hooks/text", "token_only": true, "cors": map[string]any{"origins": []string{"https://app.example"}, "methods": []string{"PUT"}}},
	}}), "endpoints", "stream", "raw", "session")
	var calls sync.Map
	h.onRaw = func(_ int, _ *hostproto.Conn, req host.RawRequest) (host.RawResponse, producer) {
		calls.Store(req.Method, req)
		return host.RawResponse{Headers: map[string]host.HeaderValues{"Set-Cookie": {"x=1"}}, Body: strBody(host.BodyText, "ok")}, nil
	}
	base := startSEngine(t, h, Config{})
	res, _ := do(t, "OPTIONS", base+"/hooks/text/x", "", nil, "Origin", "https://app.example", "Access-Control-Request-Method", "PUT")
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("preflight: %d %v", res.StatusCode, res.Header)
	}
	if _, ok := calls.Load("OPTIONS"); ok {
		t.Fatal("the host was called for a preflight")
	}
	res, body := do(t, "PUT", base+"/hooks/text/x", "text/plain", []byte("x"), "Origin", "https://app.example", "Cookie", "a=b")
	if res.StatusCode != 200 || body != "ok" || res.Header.Get("Access-Control-Allow-Origin") != "https://app.example" || res.Header.Get("Set-Cookie") != "" {
		t.Fatalf("PUT: %d %q %v", res.StatusCode, body, res.Header)
	}
	v, _ := calls.Load("PUT")
	if r := v.(host.RawRequest); r.Headers["cookie"] != "" {
		t.Fatalf("a token-only request's cookie reached the host: %v", r.Headers)
	}
}

// A manifest with raw prefixes needs the raw and stream caps.
func TestRawNeedsCaps(t *testing.T) {
	h := newSHost(t, rawExtra(t, nil), "endpoints", "stream")
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0"}
	cfg.Log = nil
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.first
	err := pc.Call(context.Background(), "ready", h.readyParams(), nil)
	if err == nil || !strings.Contains(err.Error(), `didn't declare the "raw" and "stream" caps`) {
		t.Fatalf("ready: %v", err)
	}
	<-done
}
