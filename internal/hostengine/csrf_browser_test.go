package hostengine

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vuka-lang/web/v2/internal/chrome"
)

// TestCSRFBrowser is web#228's attack in a real browser: a signed-in
// visitor opens another site's page whose form posts itself to the app's
// sign-out and sign-in endpoints. From another port of the same host the
// page is same-site, so the browser attaches the Lax session cookie and
// the engine's origin check alone refuses the post; from another site the
// browser leaves the cookie off and the check refuses it all the same.
// Either way the visitor stays signed in as themselves and the host never
// hears of the post.
func TestCSRFBrowser(t *testing.T) {
	base, h, _ := startIdentity(t, defaultIdentity)
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><form method="post" action="%s"><input name="x" value="1"></form><script>document.forms[0].submit()</script>`,
			html.EscapeString(r.URL.Query().Get("to")))
	}))
	t.Cleanup(attacker.Close)
	b := chrome.Launch(t)

	p := b.Load(base + "/me")
	var signedIn string
	if err := p.Eval(`fetch("/signin?u=7", {method: "POST", redirect: "manual"}).then(() => fetch("/me")).then((r) => r.json()).then((v) => v.user && v.user.id)`, &signedIn); err != nil || signedIn != "7" {
		t.Fatalf("the visitor's own sign-in: %q %v", signedIn, err)
	}
	me := func() string {
		t.Helper()
		var id string
		if err := p.Eval(`fetch("/me").then((r) => r.json()).then((v) => v.user ? v.user.id : "")`, &id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	sameSite := attacker.URL                                                // 127.0.0.1, another port: same site
	crossSite := strings.Replace(attacker.URL, "127.0.0.1", "localhost", 1) // another site
	for _, from := range []string{sameSite, crossSite} {
		for _, to := range []string{"/signout", "/signin?u=8"} {
			n := h.calls("request")
			a := b.Load(from + "/?to=" + base + to)
			a.Wait(`location.href.startsWith(` + jsq(base) + `) && document.readyState === "complete"`)
			if body := a.Text("body"); !strings.Contains(body, "cross-origin request refused") {
				t.Errorf("from %s to %s: the browser got %q", from, to, body)
			}
			if h.calls("request") != n {
				t.Errorf("from %s to %s: the host heard of the post", from, to)
			}
			if id := me(); id != "7" {
				t.Fatalf("from %s to %s: the visitor is now %q", from, to, id)
			}
		}
	}
}
