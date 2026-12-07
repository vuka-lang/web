package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/web/v2/internal/chrome"
)

type titleFrame struct{ Children ui.Node }

func (l *titleFrame) Render(ctx context.Context, w io.Writer) error {
	return ui.El("html", nil,
		ui.El("head", nil, ui.El("title", nil, ui.Text(ui.PageTitle(ctx)))),
		ui.El("body", nil, l.Children)).Render(ctx, w)
}

// inPage is a live page linking to another, one of a pair.
type inPage struct {
	ui.Live
	name, to string
	n        int
}

func (p *inPage) Title() string { return "Page " + p.name }
func (p *inPage) Inc()          { p.n++ }
func (p *inPage) Render() ui.Node {
	return ui.El("section", nil,
		ui.El("h1", nil, ui.Text("Page "+p.name)),
		ui.El("span", []ui.Attr{{Name: "id", Value: "n"}}, ui.Text("n"+itoa(p.n))),
		ui.El("button", []ui.Attr{{Name: "onClick", Value: ui.On(p.Inc)}}, ui.Text("+")),
		ui.Link(ui.LinkProps{Href: "/" + p.to, ID: "to-" + p.to, Children: ui.Text("to " + p.to)}),
		ui.Link(ui.LinkProps{Href: "/plain", ID: "to-plain", Children: ui.Text("plain")}))
}

var (
	bodyOf   = regexp.MustCompile(`(?s)<body[^>]*>(.*)</body>`)
	runtimeS = regexp.MustCompile(`<script src="[^"]*/live\.js[^"]*"[^>]*></script>`)
)

// inElementHost serves the app's pages the way an app with its own layout
// does: the page's markup in an element between a nav and a footer, the
// runtime told to keep to that element, the title in the app's format.
func inElementHost(app *App) http.Handler {
	const chromeHTML = `<!doctype html><html><head><meta charset="utf-8"><title>%s</title></head><body><nav id="nav">nav</nav><div id="page">%s</div><footer id="foot">foot</footer>%s</body></html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/plain":
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, strings.NewReplacer("%s", "plain").Replace(`<!doctype html><html><head><title>plain</title></head><body><nav id="nav">nav</nav><p id="plain">plain</p></body></html>`))
		case (r.URL.Path == "/a" || r.URL.Path == "/b") && r.Header.Get(NavigateHeader) == "" && r.Header.Get("Upgrade") == "":
			rec := httptest.NewRecorder()
			app.Handler().ServeHTTP(rec, r)
			body := bodyOf.FindStringSubmatch(rec.Body.String())[1]
			script := runtimeS.FindString(body)
			script = strings.Replace(script, "<script ", `<script data-vk-in="page" data-vk-title="%s · Host" data-vk-app="Vuka" `, 1)
			body = strings.Replace(body, runtimeS.FindString(body), "", 1)
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, strings.Replace(strings.Replace(strings.Replace(chromeHTML, "%s", "Head "+r.URL.Path[1:]+" · Host", 1), "%s", body, 1), "%s", script, 1))
		default:
			app.Handler().ServeHTTP(w, r)
		}
	})
}

// A page in an element of the app's own document: a link to another page
// moves it in place there, the document around it (nav, footer) staying
// the very elements they were, the title following in the app's format,
// the URL and history the runtime's, back and forward included, and a link
// to a route that isn't a page of the app an ordinary navigation.
func TestBrowserPageInElement(t *testing.T) {
	app := New(Only("none"), NoTailwind())
	frame := LayoutOf[titleFrame]()
	app.Live("/a", func() *inPage { return &inPage{name: "a", to: "b"} }, frame)
	app.Live("/b", func() *inPage { return &inPage{name: "b", to: "a"} }, frame)
	t.Cleanup(func() { app.Stop(t.Context()) })
	srv := httptest.NewServer(inElementHost(app))
	t.Cleanup(srv.Close)
	p := chrome.Launch(t).Start(srv.URL+"/a", `document.readyState === "complete"`)
	p.Wait(`document.documentElement.getAttribute("data-vk-state") === "connected"`)
	p.Eval(`window.nav = document.getElementById("nav"); window.foot = document.getElementById("foot"); window.marker = 1; true`, nil)
	chromeIntact := func(where string) {
		t.Helper()
		if got := evalString(t, p, `String(document.getElementById("nav") === window.nav && document.getElementById("foot") === window.foot && document.body.children.length)`); got != "4" && got != "5" {
			t.Fatalf("%s: the app's nav and footer are not the document's elements any more: %s", where, got)
		}
	}
	if got := evalString(t, p, `document.title`); got != "Head a · Host" {
		t.Fatalf("the join set the title to %q: the app's own title of the page stays until a move", got)
	}
	heading := func(want, path, title string) {
		t.Helper()
		p.WaitText("#page h1", want)
		if got := evalString(t, p, `location.pathname`); got != path {
			t.Fatalf("the URL is %q, want %q", got, path)
		}
		if got := evalString(t, p, `document.title`); got != title {
			t.Fatalf("the title is %q, want %q", got, title)
		}
		chromeIntact(want)
	}
	heading("Page a", "/a", "Head a · Host")
	p.Click("#page button")
	p.WaitText("#n", "n1")

	entries := evalString(t, p, `String(history.length)`)
	p.Click("#to-b")
	heading("Page b", "/b", "Page b · Host")
	if got := evalString(t, p, `String(history.length)`); got == entries {
		t.Fatalf("the move added no history entry")
	}
	p.WaitText("#n", "n0")
	p.Click("#page button")
	p.WaitText("#n", "n1")

	p.Eval(`history.back(); true`, nil)
	heading("Page a", "/a", "Page a · Host")
	p.Eval(`history.forward(); true`, nil)
	heading("Page b", "/b", "Page b · Host")
	p.Click("#page button")
	p.WaitText("#n", "n1")

	p.Click("#to-plain")
	p.Wait(`location.pathname === "/plain" && !!document.getElementById("plain")`)
	if got := evalString(t, p, `String(window.marker)`); got != "undefined" {
		t.Fatalf("a link to a route of another kind did not load the document: %s", got)
	}
}
