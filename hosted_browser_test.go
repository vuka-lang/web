package web

import (
	"net/http/httptest"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/web/v2/internal/chrome"
)

// hostedJS is what a host framework's component does: mount puts a live
// page's markup into the host element and starts the runtime on it (the
// runtime's script loaded once, as a hosted one), unmount stops it.
const hostedJS = `
window.visits = [];
window.reloads = 0;
window.mount = async (path) => {
	const doc = new DOMParser().parseFromString(await (await fetch(path)).text(), "text/html");
	const s = doc.querySelector("script[data-vk-token]");
	const token = s.getAttribute("data-vk-token");
	s.remove();
	const el = document.getElementById("host");
	el.innerHTML = doc.body.innerHTML;
	if (!window.vuka) {
		const run = document.createElement("script");
		run.src = s.getAttribute("src");
		run.setAttribute("data-vk-host", "");
		run.setAttribute("data-vk-build-id", s.getAttribute("data-vk-build-id") || "");
		await new Promise((ok) => { run.onload = ok; document.head.appendChild(run); });
	}
	window.vuka.attach(el, { token, visit: (href, o) => window.visits.push(href + (o.replace ? " replace" : "")), reload: () => window.reloads++ });
};
window.unmount = () => { window.vuka.detach(); document.getElementById("host").innerHTML = ""; };
true`

func hostedServer(t *testing.T) *chrome.Page {
	t.Helper()
	meterMounts.Store(0)
	app := New(Only("none"), NoTailwind())
	app.Live("/m", &meter{})
	app.Get("/host", func() ui.Node { return ui.Safe(`<div id="host"></div>`) })
	t.Cleanup(func() { app.Stop(t.Context()) })
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	p := chrome.Launch(t).Start(srv.URL+"/host", `document.readyState === "complete"`)
	p.Eval(hostedJS, nil)
	return p
}

// A hosted page lives in the element its host gives it: the live events of
// its markup reach the server, the document's head stays the host's, a move to another page is the host's visit
// and never the runtime's own (no history entry, no body patch), and
// detaching ends the page's connection so the next page joins its own.
func TestBrowserHostedPage(t *testing.T) {
	p := hostedServer(t)
	p.Eval(`document.title = "host"; window.mount("/m")`, nil)
	p.Wait(`document.documentElement.getAttribute("data-vk-state") === "connected"`)
	p.WaitText("#host span", "m1 n0")

	p.Click("#host button")
	p.WaitText("#host span", "m1 n1")
	if got := evalString(t, p, `document.title`); got != "host" {
		t.Fatalf("the page's render set the document's title to %q: its head is the host's", got)
	}

	entries := evalString(t, p, `String(history.length)`)
	p.Eval(`window.vuka.navigate("/elsewhere?x=1"); window.vuka.navigate("/replaced", { replace: true }); true`, nil)
	if got := evalString(t, p, `String(history.length)`); got != entries {
		t.Fatalf("history entries went from %s to %s: the host owns the URL", entries, got)
	}
	if got := evalString(t, p, `location.pathname`); got != "/host" {
		t.Fatalf("the document moved to %q", got)
	}
	const visits = `window.visits.map((v) => { const u = new URL(v.split(" ")[0]); return u.pathname + u.search + (v.endsWith(" replace") ? " replace" : ""); }).join(",")`
	if got := evalString(t, p, visits); got != "/elsewhere?x=1,/replaced replace" {
		t.Fatalf("the host's visits: %q", got)
	}

	p.Eval(`window.unmount(); true`, nil)
	p.Wait(`document.documentElement.getAttribute("data-vk-state") === "closed"`)
	p.Eval(`window.mount("/m")`, nil)
	p.Wait(`document.documentElement.getAttribute("data-vk-state") === "connected"`)
	p.WaitText("#host span", "m2 n0")
	p.Click("#host button")
	p.WaitText("#host span", "m2 n1")
}

// A hosted page whose session is gone (a token the server doesn't know, as
// after history brings back an old page) asks its host for a fresh render
// instead of loading the document.
func TestBrowserHostedReload(t *testing.T) {
	p := hostedServer(t)
	p.Eval(`window.mount("/m").then(() => { window.unmount(); const el = document.getElementById("host"); el.innerHTML = "<p>old</p>"; window.vuka.attach(el, { token: "stale", reload: () => window.reloads++, visit: () => {} }); })`, nil)
	p.Wait(`window.reloads === 1`)
	if got := evalString(t, p, `location.pathname`); got != "/host" {
		t.Fatalf("the document moved to %q", got)
	}
}
