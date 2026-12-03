package hostengine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2"
)

// The production settings (#193), end to end over the real sockets, set
// as the flags set them (Config); cmd/vuka-engine's tests set them in
// [server] and SERVER_*.

// loginFrom posts a login as the browser does, through a proxy saying the
// client is xff ("" for no X-Forwarded-For).
func (b *browser) loginFrom(xff, query string) *http.Response {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.base+"/login?"+query, nil)
	req.Header.Set("Origin", b.base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res
}

// perIPIdentity throttles an address after 2 failures, a login only after
// many: what locks is the address the throttle counts by.
var perIPIdentity = map[string]any{
	"throttle": map[string]any{"per_login": 50, "per_ip": 2, "window": "15m"}, "failed_login_time": "-1s",
}

// Behind a trusted proxy, the login throttle counts by the client's
// address from X-Forwarded-For: one client's failures lock it and not
// another client behind the same proxy.
func TestServerTrustedProxiesThrottle(t *testing.T) {
	base, _, _ := startIdentityWith(t, Config{TrustedProxies: []string{"127.0.0.1/32", "::1"}}, perIPIdentity)
	a := newBrowser(t, base)
	a.do("GET", "/")
	for i := 0; i < 2; i++ {
		if res := a.loginFrom("203.0.113.5", "login=ann&pw=wrong"); res.StatusCode != 303 {
			t.Fatalf("failure %d: %d", i, res.StatusCode)
		}
	}
	if res := a.loginFrom("203.0.113.5", "login=bob&pw=right"); res.StatusCode != 429 {
		t.Fatalf("the failing client, another login: %d, not 429", res.StatusCode)
	}
	// a hop the client wrote itself before the proxy's doesn't move it
	if res := a.loginFrom("198.51.100.1, 203.0.113.5", "login=bob&pw=right"); res.StatusCode != 429 {
		t.Fatalf("the failing client, a forged first hop: %d, not 429", res.StatusCode)
	}
	b := newBrowser(t, base)
	b.do("GET", "/")
	if res := b.loginFrom("203.0.113.9", "login=bob&pw=right"); res.StatusCode != 303 || res.Header.Get("Location") != "/" {
		t.Fatalf("another client behind the proxy: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
}

// Without trusted proxies X-Forwarded-For is the client's to write, so it
// is ignored: the throttle counts the connection's peer, and a client
// can't step out of its lock by naming another address.
func TestServerUntrustedForwardedFor(t *testing.T) {
	base, _, _ := startIdentity(t, perIPIdentity)
	a := newBrowser(t, base)
	a.do("GET", "/")
	for i := 0; i < 2; i++ {
		a.loginFrom("203.0.113.5", "login=ann&pw=wrong")
	}
	if res := a.loginFrom("203.0.113.9", "login=bob&pw=right"); res.StatusCode != 429 {
		t.Fatalf("a forged X-Forwarded-For escaped the lock: %d", res.StatusCode)
	}
	// nor does a proxy that isn't the peer: 10.0.0.0/8 trusted, the peer loopback
	base, _, _ = startIdentityWith(t, Config{TrustedProxies: []string{"10.0.0.0/8"}}, perIPIdentity)
	c := newBrowser(t, base)
	c.do("GET", "/")
	for i := 0; i < 2; i++ {
		c.loginFrom("203.0.113.5", "login=ann&pw=wrong")
	}
	if res := c.loginFrom("203.0.113.9", "login=bob&pw=right"); res.StatusCode != 429 {
		t.Fatalf("an untrusted peer's X-Forwarded-For was read: %d", res.StatusCode)
	}
}

// startSettingsEndpoints serves the endpoints app with cfg, its host
// answering every request with body.
func startSettingsEndpoints(t *testing.T, cfg Config, answer func(host.Request) (host.Response, error)) string {
	t.Helper()
	h, _ := newEndpointHost(t, answer)
	base, _, _, _ := startEngineReady(t, h, cfg, map[string]any{"manifest": endpointManifest(t), "caps": []string{"update", "endpoints"}})
	return base
}

// max_body bounds every request's body: over it is a 413 before the host
// hears of it; under it, an endpoint's body still has its own cap.
func TestServerMaxBody(t *testing.T) {
	ok := func(req host.Request) (host.Response, error) { return host.Response{Status: 204}, nil }
	base := startSettingsEndpoints(t, Config{MaxBody: 1000}, ok)
	if res, body := do(t, "POST", base+"/api/items", "text/plain", bytes.Repeat([]byte("a"), 2000)); res.StatusCode != 413 || !strings.Contains(body, "request body too large") {
		t.Fatalf("over max_body: %d %s", res.StatusCode, body)
	}
	// a body without a length, cut as it streams
	req, _ := http.NewRequest("POST", base+"/api/items", io.MultiReader(strings.NewReader(strings.Repeat("a", 600)), strings.NewReader(strings.Repeat("b", 600))))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "text/plain")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 413 {
		t.Fatalf("streamed over max_body: %v %v", res, err)
	}
	if res, _ := do(t, "POST", base+"/api/items", "text/plain", bytes.Repeat([]byte("a"), 900)); res.StatusCode != 204 {
		t.Fatalf("under max_body: %d", res.StatusCode)
	}
	// raised past an endpoint's cap, the endpoint keeps its cap
	base = startSettingsEndpoints(t, Config{MaxBody: 8 << 20}, ok)
	if res, _ := do(t, "POST", base+"/api/items", "text/plain", bytes.Repeat([]byte("a"), host.MaxEndpointBody+1)); res.StatusCode != 413 {
		t.Fatalf("over the endpoint's cap: %d", res.StatusCode)
	}
	if res, _ := do(t, "POST", base+"/api/items", "text/plain", bytes.Repeat([]byte("a"), 2<<10)); res.StatusCode != 204 {
		t.Fatalf("raised max_body: %d", res.StatusCode)
	}
}

// Uploads keep their fields' limits, as a Go app's do: max_body doesn't
// cut a file a field takes.
func TestServerMaxBodyUploads(t *testing.T) {
	h := newTestHostOf(t, hosttest.UploadBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{MaxBody: 1000}, map[string]any{"manifest": json.RawMessage(hosttest.UploadManifest), "caps": []string{"uploads"}})
	_, html := join(t, base, "/upload")
	tk := uploadTickets(t, html)
	doc := bytes.Repeat([]byte{0xA5}, 50_000)
	if code, body := uploadMultipart(t, base, "docs", tk["docs"], "data.bin", doc); code != 200 || !strings.Contains(body, `"size":50000`) {
		t.Fatalf("an upload over max_body: %d %s", code, body)
	}
}

// bigText answers every request with 8 KB of text.
func bigText(host.Request) (host.Response, error) {
	return host.Response{Body: strBody(host.BodyText, strings.Repeat("compressible text ", 450))}, nil
}

// compression: responses are compressed by default, at the level set, and
// not at all with off.
func TestServerCompression(t *testing.T) {
	sizes := map[string]int{}
	for _, level := range []string{"", "1", "11", "off"} {
		base := startSettingsEndpoints(t, Config{Compression: level}, bigText)
		res, body := do(t, "GET", base+"/api/export.csv", "", nil, "Accept-Encoding", "gzip")
		enc := res.Header.Get("Content-Encoding")
		if level == "off" {
			if enc != "" || len(body) != 8100 {
				t.Fatalf("off: %q, %d bytes", enc, len(body))
			}
			continue
		}
		if enc != "gzip" || len(body) >= 8100 {
			t.Fatalf("level %q: %q, %d bytes", level, enc, len(body))
		}
		sizes[level] = len(body)
	}
	if sizes["1"] < sizes["11"] {
		t.Fatalf("level 1 is smaller than 11: %v", sizes)
	}
}

// The security headers: the defaults, replaced field by field, or off;
// HSTS on an HTTPS request a trusted proxy reports, never on one a client
// claims.
func TestServerHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		hdr  []string
		want map[string]string
	}{
		{"defaults", Config{}, nil, map[string]string{
			"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY",
			"Content-Security-Policy": "frame-ancestors 'none'", "Referrer-Policy": "strict-origin-when-cross-origin",
			"Strict-Transport-Security": "",
		}},
		{"replaced", Config{Headers: &web.SecurityHeaders{FrameOptions: "SAMEORIGIN", CSP: "default-src 'self'", ReferrerPolicy: "-"}}, nil, map[string]string{
			"X-Frame-Options": "SAMEORIGIN", "Content-Security-Policy": "default-src 'self'", "Referrer-Policy": "", "X-Content-Type-Options": "nosniff",
		}},
		{"off", Config{NoSecurityHeaders: true}, nil, map[string]string{
			"X-Content-Type-Options": "", "X-Frame-Options": "", "Content-Security-Policy": "", "Referrer-Policy": "",
		}},
		{"https from a trusted proxy", Config{TrustedProxies: []string{"127.0.0.1", "::1"}, Headers: &web.SecurityHeaders{HSTS: time.Hour, HSTSSubdomains: true}}, []string{"X-Forwarded-Proto", "https"}, map[string]string{
			"Strict-Transport-Security": "max-age=3600; includeSubDomains",
		}},
		{"https a client claims", Config{}, []string{"X-Forwarded-Proto", "https"}, map[string]string{
			"Strict-Transport-Security": "",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := startSettingsEndpoints(t, tc.cfg, bigText)
			for _, path := range []string{"/", "/api/export.csv"} {
				res, _ := do(t, "GET", base+path, "", nil, tc.hdr...)
				for k, v := range tc.want {
					if got := res.Header.Get(k); got != v {
						t.Errorf("%s %s: %q, not %q", path, k, got, v)
					}
				}
			}
		})
	}
}

// Settings that can't be served fail ready, naming the setting.
func TestServerSettingsErrors(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{TrustedProxies: []string{"10.0.0.0/8", "proxy.internal"}}, `server.trusted_proxies (--trusted-proxies): "proxy.internal" is neither a CIDR nor an address`},
		{Config{Compression: "12"}, `server.compression (--compression): a level from 1 (fastest) to 11 (smallest), or "off"`},
		{Config{Compression: "fast"}, `server.compression (--compression): a level from 1`},
		{Config{Headers: &web.SecurityHeaders{FrameOptions: "ALLOW-FROM x"}}, `frame_options (Config.Headers): X-Frame-Options is DENY or SAMEORIGIN`},
		{Config{Headers: &web.SecurityHeaders{CSP: "a\r\nSet-Cookie: x"}}, `csp (Config.Headers): a control character`},
	} {
		if _, err := serverOptions(tc.cfg, false); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.cfg, err, tc.want)
		}
	}
	// at ready: its err, the engine ending with it
	h := newTestHost(t)
	done := make(chan error, 1)
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Compression: "0", Log: log.New(io.Discard, "", 0)}
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(hosttest.AppManifest)}, nil)
	if err == nil || !strings.Contains(err.Error(), "server.compression (--compression)") {
		t.Fatalf("ready: %v", err)
	}
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "server.compression") {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the engine didn't end")
	}
}

// Stopping drains: a request in flight when stop arrives — its host call
// running — is answered before the engine exits.
func TestServerStopDrainsRequest(t *testing.T) {
	started := make(chan struct{})
	slow := func(host.Request) (host.Response, error) {
		close(started)
		time.Sleep(500 * time.Millisecond)
		return host.Response{Body: strBody(host.BodyText, "finished")}, nil
	}
	h, _ := newEndpointHost(t, slow)
	base, pc, done, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": endpointManifest(t), "caps": []string{"update", "endpoints"}})
	got := make(chan string, 1)
	go func() {
		res, err := http.Get(base + "/api/export.csv")
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		got <- string(b)
	}()
	<-started
	if err := pc.Call(context.Background(), "stop", nil, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if g := <-got; g != "finished" {
		t.Fatalf("the request in flight: %q", g)
	}
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}
