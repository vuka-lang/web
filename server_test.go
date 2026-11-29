package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/web/v2/internal/testenv"
)

type renameOrder struct {
	Name string `form:"name"`
}

// serverRename is a server function: its id from the field "id", its
// struct from the rest of the form.
func serverRename(ctx context.Context, id int, in renameOrder, l *accessLog) (string, error) {
	if in.Name == "" {
		return "", BadRequest("an order needs a name")
	}
	l.note("rename " + in.Name)
	return in.Name, nil
}

func serverStar(id int, on bool, l *accessLog) error {
	if on {
		l.note("star")
	}
	return nil
}

func init() {
	ui.RegisterServer(serverRename, "id", "in")
	ui.RegisterServer(serverStar, "id", "on")
}

func serverPage() ui.Node {
	return ui.El("main", nil,
		ui.El("form", []ui.Attr{attr("method", "post"), attr("action", ui.ServerAction(serverRename))},
			ui.El("input", []ui.Attr{attr("name", "id"), attr("value", "7")}),
			ui.El("input", []ui.Attr{attr("name", "name")})),
		ui.El("button", []ui.Attr{attr("id", "star"), attr("onClick", ui.On(ui.JS.Push(serverStar, 7, true)))}, ui.Text("star")))
}

type liveServer struct{ ui.Live }

func (p *liveServer) Render() ui.Node { return serverPage() }

var serverActionRe = regexp.MustCompile(`action="\?_vk_server=([^"]+)"`)

// TestServerFunctions: a server function answers on the page that calls
// it, behind its guards: a plain form's post with a 303 back, the runtime's
// with JSON; a refusing guard, a forged reference, a GET are refused; on a
// live page its push still goes over HTTP.
func TestServerFunctions(t *testing.T) {
	a, _, l := ordersApp()
	a.Get("/shops/{shop}", serverPage, GuardOf[ordersGuard]())
	a.Live("/live-shops", &liveServer{})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	page := func(path string) string {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return string(b)
	}
	html := page("/shops/east")
	m := serverActionRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no server action in %s", html)
	}
	ref, _ := url.QueryUnescape(strings.ReplaceAll(m[1], "&amp;", "&"))
	refs := pushRefs(t, srv, "/shops/east")
	if len(refs) != 1 || !strings.Contains(html, `&#34;sv&#34;:[&#34;id&#34;,&#34;on&#34;]`) {
		t.Fatalf("the star's push: %v in %s", refs, html)
	}
	post := func(path string, form url.Values, header ...string) (*http.Response, string) {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		res, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res, string(b)
	}
	l.take()
	action := "/shops/east?q=1&" + ui.ServerField + "=" + url.QueryEscape(ref)
	if res, body := post(action, url.Values{"id": {"7"}, "name": {"Bo"}}, "Accept", "text/html"); res.StatusCode != 303 || res.Header.Get("Location") != "/shops/east?q=1" {
		t.Errorf("a plain form: %d %q %s", res.StatusCode, res.Header.Get("Location"), body)
	}
	if got := l.take(); got != "guard east,rename Bo" {
		t.Errorf("ran %s", got)
	}
	if res, body := post("/shops/east", url.Values{"id": {"7"}, "name": {"Cy"}}, PushHeader, ref); res.StatusCode != 200 || body != "{\"value\":\"Cy\"}\n" {
		t.Errorf("the runtime's: %d %s", res.StatusCode, body)
	}
	if res, body := post("/shops/east", url.Values{"id": {"7"}, "on": {"true"}}, PushHeader, refs[0]); res.StatusCode != 200 || body != "{}\n" {
		t.Errorf("a push: %d %s", res.StatusCode, body)
	}
	if res, body := post(action, url.Values{"id": {"7"}}, "Accept", "text/html"); res.StatusCode != 400 || !strings.Contains(body, "an order needs a name") {
		t.Errorf("a plain form's error: %d %s", res.StatusCode, body)
	}
	if res, body := post("/shops/east", url.Values{}, PushHeader, ref); res.StatusCode != 400 || !strings.Contains(body, `"an order needs a name"`) {
		t.Errorf("the runtime's error: %d %s", res.StatusCode, body)
	}
	l.take()
	if res, _ := post("/shops/east?closed=1", url.Values{"id": {"7"}, "name": {"Dee"}}, PushHeader, ref); res.StatusCode != 403 {
		t.Errorf("a refusing guard: %d", res.StatusCode)
	}
	if res, _ := post("/shops/east?closed=1&"+ui.ServerField+"="+url.QueryEscape(ref), url.Values{"id": {"7"}, "name": {"Dee"}}, "Accept", "text/html"); res.StatusCode != 403 {
		t.Errorf("a plain form behind a refusing guard: %d", res.StatusCode)
	}
	if got := l.take(); strings.Contains(got, "rename") {
		t.Errorf("ran %s behind a refusing guard", got)
	}
	if res, _ := post("/shops/east", url.Values{"name": {"x"}}, PushHeader, strings.Split(ref, ".")[0]+".forged"); res.StatusCode != 400 {
		t.Errorf("a forged reference: %d", res.StatusCode)
	}
	if res, _ := post("/orders/east", url.Values{"name": {"x"}}, PushHeader, ref); res.StatusCode != 400 {
		t.Errorf("another route's reference: %d", res.StatusCode)
	}
	if res, _ := post("/shops/east", url.Values{"name": {"x"}}, PushHeader, ref, "Sec-Fetch-Site", "cross-site"); res.StatusCode != 403 {
		t.Errorf("a cross-site call: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/shops/east", nil)
	req.Header.Set(PushHeader, ref)
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 405 {
		t.Errorf("a GET: %d", res.StatusCode)
	}
	if live := page("/live-shops"); !strings.Contains(live, `&#34;m&#34;:&#34;`) || strings.Contains(live, `&#34;h&#34;:`) {
		t.Errorf("a live page's server push goes over its socket: %s", live)
	}
}

// The runtime's side of server functions, in node over a small DOM.
func TestLiveJSServer(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	out, err := exec.Command(node, "testdata/livejs/server.js", "live.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}
