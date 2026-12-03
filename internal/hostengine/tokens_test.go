package hostengine

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// APIs and bearer credentials (#188) end to end, over the real sockets:
// identityManifest's app with a token-only /api/ prefix allowing one
// other origin, endpoints under it issuing, using and revoking tokens.

const shopOrigin = "https://shop.example"

// apiHost is idHost answering the API's endpoints too.
type apiHost struct {
	*idHost
	mu   sync.Mutex
	auth []string // the authorization header each /api/me call saw
}

func (h *apiHost) Request(ctx context.Context, req host.Request) (host.Response, error) {
	if !strings.HasPrefix(req.Endpoint, "/api/") {
		return h.idHost.Request(ctx, req)
	}
	h.note("request", req.Visitor)
	q := func(k string) string {
		if vs := req.Query[k]; len(vs) > 0 {
			return vs[0]
		}
		return ""
	}
	js := func(v any) (host.Response, error) {
		b, _ := json.Marshal(v)
		return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: b}}, nil
	}
	switch req.Method + " " + req.Endpoint {
	case "POST /api/token": // a token endpoint: the password checked by the host
		uid := q("u")
		ok := q("pw") == "right"
		w := &host.SessionWrite{Login: &host.LoginAttempt{Login: "user" + uid, User: uid, OK: ok}}
		if !ok {
			return host.Response{Status: 401, Session: w}, nil
		}
		var tr host.IssueTokenResult
		if err := h.pc.Call(ctx, "issue_token", host.IssueTokenRequest{User: uid, Name: "cli", TTL: q("ttl")}, &tr); err != nil {
			return host.Response{}, err
		}
		res, _ := js(map[string]any{"access_token": tr.Token, "token_type": "Bearer", "expires_in": tr.ExpiresIn})
		res.Session = w
		return res, nil
	case "POST /api/revoke": // a sign-out of the token the request carries
		tok := strings.TrimSpace(strings.TrimPrefix(req.Headers["authorization"], "Bearer "))
		if err := h.pc.Call(ctx, "revoke_token", host.RevokeTokenRequest{Token: tok}, nil); err != nil {
			return host.Response{}, err
		}
		return host.Response{Status: 204}, nil
	case "POST /api/remember": // a session write, which a token-only request has nowhere to keep
		return host.Response{Status: 204, Session: &host.SessionWrite{Set: map[string]any{"x": 1}}}, nil
	case "GET /api/me", "GET /api/orders":
		h.mu.Lock()
		h.auth = append(h.auth, req.Headers["authorization"])
		h.mu.Unlock()
		return js(req.Visitor)
	}
	return host.Response{Status: 404}, nil
}

func (h *apiHost) lastAuth() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.auth) == 0 {
		return "<none>"
	}
	return h.auth[len(h.auth)-1]
}

// apiManifest is identityManifest with the /api/ prefix, its endpoints and
// config (a [jwt] table, say), and the gated page /mine.
func apiManifest(t *testing.T, config []any) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(identityManifest(t, defaultIdentity), &m); err != nil {
		t.Fatal(err)
	}
	m["endpoints"] = append(m["endpoints"].([]any),
		map[string]any{"method": "POST", "path": "/api/token"},
		map[string]any{"method": "POST", "path": "/api/revoke"},
		map[string]any{"method": "POST", "path": "/api/remember"},
		map[string]any{"method": "GET", "path": "/api/me"},
		map[string]any{"method": "GET", "path": "/api/orders", "auth": map[string]any{"requires": []any{"orders.read"}}},
	)
	m["api"] = []any{map[string]any{"prefix": "/api/", "token_only": true, "cors": map[string]any{"origins": []any{shopOrigin}, "methods": []any{"GET", "POST"}, "expose_headers": []any{"ETag"}}}}
	if config != nil {
		m["config"] = config
	}
	b, _ := json.Marshal(m)
	return b
}

// startAPI serves apiHost's app; the engine logs into logs.
func startAPI(t *testing.T, config []any, logs io.Writer) (string, *apiHost, *hostproto.Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ah := &apiHost{idHost: &idHost{
		Guarded: hosttest.NewGuarded(hosttest.LayoutBehaviors(), hosttest.LayoutGuards()),
		users: map[string]*testUser{
			"7": {name: "Ann", perms: []string{"orders.read"}},
			"8": {name: "Bob", roles: []string{"staff"}},
		},
		loads: map[string]int{}, seen: map[string][]*host.Visitor{},
	}}
	h := &testHost{Fake: ah.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(ah))
		ah.pc = pc
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	cfg := Config{}
	if logs != nil {
		cfg.Log = log.New(logs, "", 0)
	}
	caps := []string{"update", "guards", "layouts", "endpoints", "session", "identity"}
	base, pc, _, _ := startEngineReady(t, h, cfg, map[string]any{"manifest": apiManifest(t, config), "caps": caps})
	return base, ah, pc
}

// call is an API client's request: no cookie jar, the headers given.
func call(t *testing.T, method, url string, hdr ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func bearer(tok string) []string { return []string{"Authorization", "Bearer " + tok} }

// issue is a token for uid from the API's token endpoint.
func issue(t *testing.T, base, uid string, query ...string) string {
	t.Helper()
	q := "?u=" + uid + "&pw=right"
	for _, s := range query {
		q += "&" + s
	}
	res, body := call(t, "POST", base+"/api/token"+q, "Origin", shopOrigin, "Sec-Fetch-Site", "cross-site")
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal([]byte(body), &tr); res.StatusCode != 200 || !strings.HasPrefix(tr.AccessToken, host.TokenPrefix) || tr.ExpiresIn < 0 {
		t.Fatalf("issue: %d %s", res.StatusCode, body)
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Fatalf("a token-only answer set a cookie: %v", res.Header["Set-Cookie"])
	}
	return tr.AccessToken
}

func visitorOfBody(t *testing.T, body string) host.Visitor {
	t.Helper()
	var v host.Visitor
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("not a visitor: %s", body)
	}
	return v
}

// CORS: the engine answers preflights before routing, says which origin
// may read an answer, and refuses nothing a browser would enforce itself.
func TestAPICORS(t *testing.T) {
	base, _, _ := startAPI(t, nil, nil)
	res, _ := call(t, "OPTIONS", base+"/api/orders", "Origin", shopOrigin, "Access-Control-Request-Method", "POST", "Access-Control-Request-Headers", "authorization, content-type")
	h := res.Header
	if res.StatusCode != 204 || h.Get("Access-Control-Allow-Origin") != shopOrigin || h.Get("Access-Control-Allow-Methods") != "GET, POST" ||
		h.Get("Access-Control-Allow-Headers") != "Content-Type, Authorization" || h.Get("Access-Control-Max-Age") != "300" || h.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("preflight: %d %v", res.StatusCode, h)
	}
	res, _ = call(t, "OPTIONS", base+"/api/orders", "Origin", "https://elsewhere.example", "Access-Control-Request-Method", "POST")
	if res.StatusCode != 204 || res.Header.Get("Access-Control-Allow-Origin") != "" || res.Header.Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("a refused origin's preflight: %d %v", res.StatusCode, res.Header)
	}
	res, _ = call(t, "GET", base+"/api/me", "Origin", shopOrigin)
	if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != shopOrigin || res.Header.Get("Access-Control-Expose-Headers") != "Etag" || !strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Origin") {
		t.Fatalf("an allowed origin's call: %d %v", res.StatusCode, res.Header)
	}
	res, _ = call(t, "GET", base+"/api/me", "Origin", "https://elsewhere.example")
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("a refused origin's call: %v", res.Header)
	}
	// outside the prefix, no CORS and the cross-origin check stands
	res, _ = call(t, "OPTIONS", base+"/me", "Origin", shopOrigin, "Access-Control-Request-Method", "GET")
	if res.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("a preflight outside the prefix: %v", res.Header)
	}
	res, _ = call(t, "POST", base+"/signin?u=7", "Origin", shopOrigin, "Sec-Fetch-Site", "cross-site")
	if res.StatusCode != 403 {
		t.Fatalf("a cross-site POST outside the prefix: %d", res.StatusCode)
	}
}

// A token round trip: a token endpoint (another origin's script, no
// cookie) issues one; it signs the API's requests in for the gates, the
// host seeing its Authorization; revoking it ends it. The engine never
// writes a token in its logs.
func TestBearerRoundTrip(t *testing.T) {
	var logs bytes.Buffer
	var lmu sync.Mutex
	base, h, pc := startAPI(t, nil, lockedWriter{&logs, &lmu})
	tok := issue(t, base, "7")

	res, body := call(t, "GET", base+"/api/me", bearer(tok)...)
	v := visitorOfBody(t, body)
	if res.StatusCode != 200 || v.User == nil || v.User.ID != "7" || v.User.Record.(map[string]any)["name"] != "Ann" || v.ID != "" || res.Header.Get("Set-Cookie") != "" {
		t.Fatalf("an authed request: %d %s", res.StatusCode, body)
	}
	if got := h.lastAuth(); got != "Bearer "+tok {
		t.Fatal("the token-only endpoint's host didn't get the Authorization header")
	}
	if res, body := call(t, "GET", base+"/api/orders", bearer(tok)...); res.StatusCode != 200 {
		t.Fatalf("the gate with orders.read: %d %s", res.StatusCode, body)
	}
	if res, body := call(t, "GET", base+"/api/orders", bearer(issue(t, base, "8"))...); res.StatusCode != 403 || !strings.Contains(res.Header.Get("Content-Type"), "json") {
		t.Fatalf("the gate without orders.read: %d %s %v", res.StatusCode, body, res.Header)
	}
	// a page outside the prefix reads the bearer too (auth reads it on every route)
	if res, body := call(t, "GET", base+"/secret", bearer(tok)...); res.StatusCode != 200 || visitorOfBody(t, body).User.ID != "7" {
		t.Fatalf("a gated endpoint outside the prefix: %d %s", res.StatusCode, body)
	}
	if res, _ := call(t, "POST", base+"/api/revoke", append(bearer(tok), "Origin", shopOrigin, "Sec-Fetch-Site", "cross-site")...); res.StatusCode != 204 {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	res, body = call(t, "GET", base+"/api/me", bearer(tok)...)
	if res.StatusCode != 401 || !strings.Contains(body, "invalid or expired token") || !strings.Contains(res.Header.Get("Content-Type"), "json") {
		t.Fatalf("a revoked token: %d %s %v", res.StatusCode, body, res.Header)
	}
	// anonymous: the gate's 401 says how to authenticate; a browser's
	// page visit (Accept: text/html) goes to the login page, as auth's gates
	res, body = call(t, "GET", base+"/api/orders", "Accept", "application/json")
	if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != "Bearer" || !strings.Contains(res.Header.Get("Content-Type"), "json") {
		t.Fatalf("anonymous: %d %s %v", res.StatusCode, body, res.Header)
	}
	if res, _ := call(t, "GET", base+"/api/orders", "Accept", "text/html"); res.StatusCode != 302 || !strings.HasPrefix(res.Header.Get("Location"), "/login?next=") {
		t.Fatalf("an anonymous browser visit: %d %v", res.StatusCode, res.Header)
	}
	for _, bad := range []string{"vka_nope", "vka_" + strings.Repeat("A", 43), "something", "a.b.c"} {
		if res, _ := call(t, "GET", base+"/api/me", bearer(bad)...); res.StatusCode != 401 {
			t.Errorf("a bad credential: %d", res.StatusCode)
		}
	}
	// a JWT without [jwt] is refused
	if res, _ := call(t, "GET", base+"/api/me", bearer(signHS256(t, []byte(strings.Repeat("k", 32)), "HS256", map[string]any{"sub": "7", "exp": time.Now().Add(time.Hour).Unix()}))...); res.StatusCode != 401 {
		t.Errorf("a JWT without [jwt]: %d", res.StatusCode)
	}

	// the calls' refusals
	for _, c := range []struct {
		method string
		params any
		code   string
	}{
		{"issue_token", host.IssueTokenRequest{}, "bad_params"},
		{"issue_token", host.IssueTokenRequest{User: "7", TTL: "forever"}, "bad_params"},
		{"issue_token", host.IssueTokenRequest{User: "7", TTL: "100000h"}, "bad_params"},
		{"revoke_token", host.RevokeTokenRequest{Token: "not-one"}, "bad_params"},
		{"revoke_user", host.RevokeUserRequest{}, "bad_params"},
	} {
		var he *host.Error
		if err := pc.Call(context.Background(), c.method, c.params, nil); !errors.As(err, &he) || he.Code != c.code {
			t.Errorf("%s %+v: %v", c.method, c.params, err)
		}
	}
	lmu.Lock()
	defer lmu.Unlock()
	if strings.Contains(logs.String(), tok) || strings.Contains(logs.String(), "vka_") {
		t.Errorf("the engine's log holds a token:\n%s", logs.String())
	}
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// A token-only prefix keeps the session off: a browser signed in with its
// cookie is anonymous there, no cookie is minted, a session write is the
// no_session error, and the token endpoint's login report still counts in
// the throttle (3 failures per login, defaultIdentity's).
func TestTokenOnlyHasNoSession(t *testing.T) {
	base, _, _ := startAPI(t, nil, nil)
	b := newBrowser(t, base)
	b.do("POST", "/signin?u=7")
	if b.me().User == nil {
		t.Fatal("not signed in")
	}
	if res, body := b.do("GET", "/api/me"); res.StatusCode != 200 || visitorOfBody(t, body).User != nil || visitorOfBody(t, body).ID != "" || res.Header.Get("Set-Cookie") != "" {
		t.Fatalf("the session under the token-only prefix: %d %s %v", res.StatusCode, body, res.Header)
	}
	if res, _ := b.do("POST", "/api/remember"); res.StatusCode != 500 {
		t.Fatalf("a token-only session write: %d", res.StatusCode)
	}
	for range 3 {
		if res, _ := call(t, "POST", base+"/api/token?u=7&pw=wrong"); res.StatusCode != 401 {
			t.Fatalf("a wrong password: %d", res.StatusCode)
		}
	}
	res, body := call(t, "POST", base+"/api/token?u=7&pw=right")
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("a right password while throttled: %d %s", res.StatusCode, body)
	}
}

// Expiry, revoke_user (tokens, sessions), and a live page signed in with
// a token closing when it is revoked.
func TestBearerEnds(t *testing.T) {
	base, _, pc := startAPI(t, nil, nil)
	short := issue(t, base, "7", "ttl=50ms")
	time.Sleep(100 * time.Millisecond)
	if res, _ := call(t, "GET", base+"/api/me", bearer(short)...); res.StatusCode != 401 {
		t.Fatalf("an expired token: %d", res.StatusCode)
	}

	tok := issue(t, base, "7")
	ws := joinWithToken(t, base, "/mine", tok)
	if err := pc.Call(context.Background(), "revoke_token", host.RevokeTokenRequest{Token: tok}, nil); err != nil {
		t.Fatal(err)
	}
	if s := closed(t, ws); s != 4001 {
		t.Fatalf("the token's live page: %d", s)
	}

	a, b := issue(t, base, "7"), issue(t, base, "7")
	other := issue(t, base, "8")
	br := newBrowser(t, base)
	br.do("POST", "/signin?u=7")
	if err := pc.Call(context.Background(), "revoke_user", host.RevokeUserRequest{ID: "7"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, tk := range []string{a, b} {
		if res, _ := call(t, "GET", base+"/api/me", bearer(tk)...); res.StatusCode != 401 {
			t.Errorf("a revoked user's token: %d", res.StatusCode)
		}
	}
	if br.me().User != nil {
		t.Error("the revoked user's session is still signed in")
	}
	if res, _ := call(t, "GET", base+"/api/me", bearer(other)...); res.StatusCode != 200 {
		t.Errorf("another user's token: %d", res.StatusCode)
	}
}

// joinWithToken loads path and joins its live page, both with the bearer
// token (an app's own client, not a browser).
func joinWithToken(t *testing.T, base, path, tok string) *websocket.Conn {
	t.Helper()
	res, html := call(t, "GET", base+path, bearer(tok)...)
	m := tokenRe.FindStringSubmatch(html)
	if res.StatusCode != 200 || m == nil {
		t.Fatalf("%s with a token: %d %s", path, res.StatusCode, html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hdr := http.Header{"Origin": {base}, "Authorization": {"Bearer " + tok}}
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	send(t, ws, map[string]any{"type": "join", "ref": 1})
	if r := must(t, ws); r.Type != live.Render {
		t.Fatalf("join: %+v", r)
	}
	return ws
}

// The engine keeps its tokens in memory, as auth's MemoryTokens: a token
// issued by one engine run is unknown to the next.
func TestBearerTokensEndWithTheEngine(t *testing.T) {
	base, _, _ := startAPI(t, nil, nil)
	tok := issue(t, base, "7")
	base2, _, _ := startAPI(t, nil, nil)
	if res, _ := call(t, "GET", base2+"/api/me", bearer(tok)...); res.StatusCode != 401 {
		t.Fatalf("a token of another engine run: %d", res.StatusCode)
	}
}

func signHS256(t *testing.T, key []byte, alg string, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	s := enc(map[string]string{"alg": alg, "typ": "JWT"}) + "." + enc(claims)
	if alg == "none" {
		return s + "."
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(s))
	return s + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// jwtRan: the [jwt] table is declared once per process (web/config's
// tables have one owner), so the JWT test runs once.
var jwtRan atomic.Bool

// JWTs verified with the app's [jwt] table: accepted with the right key,
// audience and expiry; refused with a bad signature, another audience,
// past expiry, alg none or another algorithm, a user load_user doesn't
// find, or issued before revoke_user.
func TestBearerJWT(t *testing.T) {
	if !jwtRan.CompareAndSwap(false, true) {
		t.Skip("[jwt] is declared once per process")
	}
	key := make([]byte, 32)
	rand.Read(key)
	secret := base64.RawURLEncoding.EncodeToString(key)
	cfg := []any{map[string]any{"section": "jwt", "fields": map[string]any{"key": "string", "audience": "string", "leeway": "duration"},
		"defaults": map[string]any{"key": secret, "audience": "shop", "leeway": "1s"}}}
	base, _, pc := startAPI(t, cfg, nil)
	now := time.Now()
	claims := func(sub string, mod func(map[string]any)) map[string]any {
		c := map[string]any{"sub": sub, "aud": []string{"other", "shop"}, "exp": now.Add(time.Hour).Unix(), "iat": now.Add(-time.Minute).Unix()}
		if mod != nil {
			mod(c)
		}
		return c
	}
	good := signHS256(t, []byte(secret), "HS256", claims("7", nil))
	res, body := call(t, "GET", base+"/api/orders", bearer(good)...)
	if res.StatusCode != 200 || visitorOfBody(t, body).User.ID != "7" {
		t.Fatalf("a good JWT: %d %s", res.StatusCode, body)
	}
	for name, tok := range map[string]string{
		"bad signature": signHS256(t, []byte(secret+"x"), "HS256", claims("7", nil)),
		"wrong aud":     signHS256(t, []byte(secret), "HS256", claims("7", func(c map[string]any) { c["aud"] = "elsewhere" })),
		"expired":       signHS256(t, []byte(secret), "HS256", claims("7", func(c map[string]any) { c["exp"] = now.Add(-time.Minute).Unix() })),
		"not yet":       signHS256(t, []byte(secret), "HS256", claims("7", func(c map[string]any) { c["nbf"] = now.Add(time.Minute).Unix() })),
		"no exp":        signHS256(t, []byte(secret), "HS256", claims("7", func(c map[string]any) { delete(c, "exp") })),
		"alg none":      signHS256(t, nil, "none", claims("7", nil)),
		"alg HS384":     signHS256(t, []byte(secret), "HS384", claims("7", nil)),
		"alg RS256":     signHS256(t, []byte(secret), "RS256", claims("7", nil)),
		"no such user":  signHS256(t, []byte(secret), "HS256", claims("99", nil)),
	} {
		if res, _ := call(t, "GET", base+"/api/me", bearer(tok)...); res.StatusCode != 401 {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
	}
	if err := pc.Call(context.Background(), "revoke_user", host.RevokeUserRequest{ID: "7"}, nil); err != nil {
		t.Fatal(err)
	}
	if res, _ := call(t, "GET", base+"/api/me", bearer(good)...); res.StatusCode != 401 {
		t.Errorf("a JWT issued before revoke_user: %d", res.StatusCode)
	}
	later := signHS256(t, []byte(secret), "HS256", claims("7", func(c map[string]any) { c["iat"] = time.Now().Add(2 * time.Second).Unix() }))
	if res, _ := call(t, "GET", base+"/api/me", bearer(later)...); res.StatusCode != 200 {
		t.Errorf("a JWT issued after revoke_user: %d", res.StatusCode)
	}
}

// The [jwt] table as a verifier: off without a key, a short key or both
// keys refused, a public key read from a PEM block or file.
func TestJWTConfig(t *testing.T) {
	if c, err := jwtConfig(map[string]any{"jwt": map[string]any{"audience": "shop"}}); c != nil || err != nil {
		t.Fatalf("no key: %v %v", c, err)
	}
	if _, err := jwtConfig(map[string]any{"jwt": map[string]any{"key": "short"}}); err == nil || !strings.Contains(err.Error(), "key is shorter than 32 bytes") {
		t.Fatalf("a short key: %v", err)
	}
	pemKey := testRSAPublicPEM(t)
	c, err := jwtConfig(map[string]any{"jwt": map[string]any{"public_key": pemKey, "issuer": "idp", "leeway": 30.0}})
	if err != nil || c.PublicKey == nil || c.Issuer != "idp" || c.Leeway != 30*time.Second {
		t.Fatalf("a public key: %+v %v", c, err)
	}
	p := filepath.Join(t.TempDir(), "pub.pem")
	os.WriteFile(p, []byte(pemKey), 0o600)
	if c, err := jwtConfig(map[string]any{"jwt": map[string]any{"public_key": p}}); err != nil || c.PublicKey == nil {
		t.Fatalf("a public key file: %v", err)
	}
	if _, err := jwtConfig(map[string]any{"jwt": map[string]any{"public_key": pemKey, "key": strings.Repeat("k", 32)}}); err == nil || !strings.Contains(err.Error(), "one of them") {
		t.Fatalf("both keys: %v", err)
	}
}

func testRSAPublicPEM(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// What web.CORS refuses fails the app's build, with web's codes: an origin
// with a path, credentials from any origin, credentials under token_only.
func TestAPIRefusedByWeb(t *testing.T) {
	for _, tc := range []struct{ api, want string }{
		{`{"prefix": "/api/", "cors": {"origins": ["https://shop.example/x"]}}`, "E0430"},
		{`{"prefix": "/api/", "cors": {"origins": ["*"], "credentials": true}}`, "Credentials with AnyOrigin"},
		{`{"prefix": "/api/", "token_only": true, "cors": {"origins": ["https://shop.example"], "credentials": true}}`, "Credentials under TokenOnly"},
	} {
		var m map[string]any
		json.Unmarshal([]byte(hosttest.AppManifest), &m)
		var api any
		json.Unmarshal([]byte(tc.api), &api)
		m["api"] = []any{api}
		b, _ := json.Marshal(m)
		hm, err := host.DecodeManifest(b)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewApp(hm, hosttest.NewFake(hosttest.Behaviors())); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.api, err)
		}
	}
}
