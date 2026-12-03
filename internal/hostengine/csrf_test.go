package hostengine

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/web/v2/auth"
)

// CSRF for host apps (vuka-lang/web#228): the engine's app is a web.App, so
// a host app's unsafe requests take a Go app's two checks — the
// cross-origin check (Sec-Fetch-Site, else Origin, net/http's
// CrossOriginProtection) on every one, and the CSRF token on one saying
// nothing of where it comes from while carrying the session cookie
// (web.SessionCookies(VisitorCookie)). These tests send what another
// site's page makes a browser send — the victim's cookies attached — at a
// session-writing endpoint, at sign-in and sign-out, and at a form posted
// without script, and check each is refused before the host hears of it.

const evilOrigin = "https://evil.example"

// forge sends method path from b's browser — its cookie jar attached, as
// a browser attaches cookies to a request another page makes — with hdr
// (name, value pairs) and body as a form's url-encoded fields.
func forge(b *browser, method, path string, body url.Values, hdr ...string) (*http.Response, string) {
	b.t.Helper()
	var r io.Reader
	if body != nil {
		r = strings.NewReader(body.Encode())
	}
	req, _ := http.NewRequest(method, b.base+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res, string(out)
}

// attacks are the ways another site's page posts to the app, by what
// the browser says of where the request comes from.
func attacks(base string) []struct {
	name string
	hdr  []string
} {
	sibling := "http://sub." + strings.TrimPrefix(base, "http://")
	return []struct {
		name string
		hdr  []string
	}{
		{"cross-site, fetch metadata and origin", []string{"Sec-Fetch-Site", "cross-site", "Origin", evilOrigin}},
		{"cross-site, a form post taking HTML", []string{"Sec-Fetch-Site", "cross-site", "Origin", evilOrigin, "Accept", "text/html"}},
		{"fetch metadata only", []string{"Sec-Fetch-Site", "cross-site"}},
		{"origin only (no fetch metadata)", []string{"Origin", evilOrigin}},
		{"an opaque origin", []string{"Origin", "null"}},
		{"a sibling subdomain (same-site, cookies attached under Lax)", []string{"Sec-Fetch-Site", "same-site", "Origin", sibling}},
		{"says nothing of its origin, no token", nil},
	}
}

func (h *idHost) calls(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.seen[method])
}

// (a) and (c): a signed-in visitor's session can't be written by another
// site — not signed in as someone else (login CSRF, through the sign-in
// endpoint or the password check), not signed out — and the host never
// hears of the request. The same browser's own posts pass, as does a
// client sending no cookie and no origin (a server's call), as in a Go app.
func TestCSRFSessionEndpoints(t *testing.T) {
	base, h, _ := startIdentity(t, defaultIdentity)
	a := newBrowser(t, base)
	if res, _ := a.do("POST", "/signin?u=7"); res.StatusCode != 303 {
		t.Fatalf("the visitor's own sign-in: %d", res.StatusCode)
	}
	cookie := a.cookie()
	targets := []struct {
		path string
		body url.Values
	}{
		{"/signin?u=8", nil},
		{"/login?login=bob&pw=right", nil},
		{"/login", url.Values{"login": {"bob"}, "pw": {"right"}}},
		{"/signout", nil},
	}
	for _, tg := range targets {
		for _, at := range attacks(base) {
			n := h.calls("request")
			res, body := forge(a, "POST", tg.path, tg.body, at.hdr...)
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("POST %s, %s: %d, want 403", tg.path, at.name, res.StatusCode)
				continue
			}
			want := "cross-origin request refused"
			if at.hdr == nil {
				want = "no valid CSRF token"
			}
			if !strings.Contains(body, want) {
				t.Errorf("POST %s, %s: the refusal %q", tg.path, at.name, body)
			}
			if visitorCookieOf(res) != nil {
				t.Errorf("POST %s, %s: a refusal set the session cookie", tg.path, at.name)
			}
			if h.calls("request") != n {
				t.Errorf("POST %s, %s: the host heard of it", tg.path, at.name)
			}
		}
	}
	if v := a.me(); v.User == nil || v.User.ID != "7" || a.cookie() != cookie {
		t.Fatalf("the session after the attacks: %+v, cookie kept %v", v.User, a.cookie() == cookie)
	}

	// sign-out is a POST: a GET (a link, an <img>) is no sign-out
	if res, _ := forge(a, "GET", "/signout", nil, "Sec-Fetch-Site", "cross-site"); res.StatusCode == 303 {
		t.Fatal("GET /signout signed out")
	}
	if v := a.me(); v.User == nil || v.User.ID != "7" {
		t.Fatal("a GET signed the visitor out")
	}

	// another site's POST reaches the app without the Lax cookie: its
	// refusal sets none, which would replace the visitor's session with an
	// empty one (a sign-out); a link from another site (a GET, the cookie
	// sent when the browser has one) still starts a session
	for _, at := range attacks(base) {
		if at.hdr == nil {
			continue
		}
		res, _ := call(t, "POST", base+"/signout", at.hdr...)
		if res.StatusCode != http.StatusForbidden || visitorCookieOf(res) != nil {
			t.Errorf("a cookie-less POST, %s: %d %v", at.name, res.StatusCode, res.Header["Set-Cookie"])
		}
	}
	if res, _ := call(t, "GET", base+"/", "Sec-Fetch-Site", "cross-site"); visitorCookieOf(res) == nil {
		t.Error("a link from another site started no session")
	}

	// a server's call (no cookie, no origin) is no browser's: it passes,
	// as in a Go app, and signs nobody but itself in
	if res, _ := call(t, "POST", base+"/signin?u=8"); res.StatusCode != 303 {
		t.Fatalf("a cookie-less call: %d", res.StatusCode)
	}
	if v := a.me(); v.User == nil || v.User.ID != "7" {
		t.Fatal("a cookie-less call changed the visitor's session")
	}
	// the visitor's own posts pass
	if res, _ := a.do("POST", "/signout"); res.StatusCode != 303 {
		t.Fatalf("the visitor's own sign-out: %d", res.StatusCode)
	}
	if v := a.me(); v.User != nil {
		t.Fatal("still signed in after the visitor's own sign-out")
	}
}

var hiddenRe = regexp.MustCompile(`<input type="hidden" name="(_vk_[a-z]+)" value="([^"]*)">`)

// formFields are page's form's hidden fields (the form's name, its CSRF
// token) with the fields filled.
func formFields(t *testing.T, page string) url.Values {
	t.Helper()
	v := url.Values{}
	for _, m := range hiddenRe.FindAllStringSubmatch(page, -1) {
		v.Set(m[1], m[2])
	}
	if v.Get("_vk_csrf") == "" {
		t.Fatalf("the form renders no CSRF token: %s", page)
	}
	for k, vs := range filled() {
		v[k] = vs
	}
	return v
}

// (b): a host form posted without script (ui#165) carries the token the
// engine renders into it. Another site's post of it is refused — with the
// token too: the origin check comes first — and so is a post saying
// nothing of its origin without the token or with another visitor's; the
// host's submit event never runs. The visitor's own post passes.
func TestCSRFHostFormPost(t *testing.T) {
	base, h := startJoin(t, "", "form_errors", "forms")
	victim, other := newBrowser(t, base), newBrowser(t, base)
	_, page := victim.do("GET", "/join")
	fields := formFields(t, page)
	_, otherPage := other.do("GET", "/join")
	foreign := formFields(t, otherPage).Get("_vk_csrf")
	if foreign == fields.Get("_vk_csrf") {
		t.Fatal("two visitors got one token")
	}

	without := url.Values{}
	for k, v := range fields {
		without[k] = v
	}
	without.Del("_vk_csrf")
	stolen := url.Values{}
	for k, v := range fields {
		stolen[k] = v
	}
	stolen.Set("_vk_csrf", foreign)
	for _, at := range attacks(base) {
		body := fields
		if at.hdr == nil {
			body = without
		}
		if res, out := forge(victim, "POST", "/join", body, at.hdr...); res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d, want 403\n%s", at.name, res.StatusCode, out)
		}
	}
	if res, _ := forge(victim, "POST", "/join", stolen); res.StatusCode != http.StatusForbidden {
		t.Errorf("another visitor's token: %d, want 403", res.StatusCode)
	}
	if res, _ := forge(victim, "POST", "/join", fields, "X-CSRF-Token", foreign); res.StatusCode != http.StatusForbidden {
		t.Errorf("another visitor's token in the header: %d, want 403", res.StatusCode)
	}
	if n := len(h.CallsOf("event")); n != 0 {
		t.Fatalf("a refused post reached the host's submit %d times", n)
	}

	// an old browser's post (no origin, no fetch metadata) with the form's
	// own token passes, as a modern browser's same-origin post does
	if res, out := forge(victim, "POST", "/join", fields); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("the form's own token: %d\n%s", res.StatusCode, out)
	}
	if n := len(h.CallsOf("event")); n != 1 {
		t.Fatalf("the visitor's post reached the host's submit %d times, want 1", n)
	}
	otherFields := formFields(t, otherPage)
	otherFields.Del("_vk_csrf")
	if res, out := forge(other, "POST", "/join", otherFields, "Sec-Fetch-Site", "same-origin", "Origin", base); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("a same-origin post: %d\n%s", res.StatusCode, out)
	}
	if n := len(h.CallsOf("event")); n != 2 {
		t.Fatalf("a same-origin post: the host's submit ran %d times in all, want 2", n)
	}
}

// The session cookie's flags are auth's session cookie's: HttpOnly, Lax,
// the whole site, and Secure on an HTTPS request — TLS, or a proxy's
// X-Forwarded-Proto — or on every response with SecureCookie.
func TestCSRFSessionCookieFlags(t *testing.T) {
	base, _, _ := startIdentity(t, defaultIdentity)
	for _, tc := range []struct {
		hdr    []string
		secure bool
	}{{nil, false}, {[]string{"X-Forwarded-Proto", "https"}, true}} {
		res, _ := call(t, "GET", base+"/", tc.hdr...)
		c := visitorCookieOf(res)
		if c == nil || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Secure != tc.secure {
			t.Fatalf("%v: the cookie %v", tc.hdr, res.Header["Set-Cookie"])
		}
	}
	base, _, _ = startIdentityWith(t, Config{SecureCookie: true}, defaultIdentity)
	res, _ := call(t, "GET", base+"/")
	if c := visitorCookieOf(res); c == nil || !c.Secure {
		t.Fatalf("SecureCookie: %v", res.Header["Set-Cookie"])
	}
}

// The engine's ?next= check (the login page's next when a gate sends a
// visitor there) is auth.SafeNext's, case for case.
func TestSafeNextIsAuths(t *testing.T) {
	for _, next := range []string{
		"", "/", "/orders", "/a?b=1#c", "//evil.example", "/\\evil.example", "\\\\evil.example",
		"/\t/evil.example", "/\n/evil.example", "/\r/evil.example", "/%09/evil.example", "/\x00",
		"https://evil.example", "http:/evil.example", "javascript:alert(1)", "evil.example",
		"/a\\b", "/\x7f", "/" + strings.Repeat("a", 2048), "///evil.example", "/.//evil.example",
	} {
		if got, want := safeNext(next), auth.SafeNext(next); got != want {
			t.Errorf("safeNext(%q) = %v, auth.SafeNext %v", next, got, want)
		}
	}
}
