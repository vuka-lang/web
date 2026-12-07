package web

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/vuka-lang/web/v2/internal/chrome"
)

// A page the app took events over HTTP for runs them as POSTs on its own URL
// with the framework's token (data-vk-csrf from LiveCSRF), over the event
// stream, never a socket; a refused POST (419) reaches the page as an error
// and vk:http-error, and the next event goes on.
func TestBrowserLiveEventsOverHTTP(t *testing.T) {
	var refused atomic.Int32
	token := "tok"
	app := eventsApp(&refused, LiveCSRF(func(*http.Request) string { return token }))
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)
	b := chrome.Launch(t)
	p := b.Start(srv.URL+"/probe", liveConnected, `window.__sockets = 0; const W = window.WebSocket; window.WebSocket = class extends W { constructor(...a) { super(...a); window.__sockets++; } }; document.addEventListener("vk:http-error", (e) => { window.__http = e.detail })`)
	p.Click("button")
	p.Wait(`document.querySelector("span").textContent.startsWith("seen req")`)
	var sockets int
	if err := p.Eval(`window.__sockets`, &sockets); err != nil || sockets != 0 {
		t.Fatalf("the page opened %d sockets (%v)", sockets, err)
	}
	if refused.Load() != 0 {
		t.Fatalf("%d POSTs refused: the runtime didn't send the token", refused.Load())
	}

	// the framework rotates its token: the page's is stale, the next POST is
	// refused, the page hears of it, and the event after it still runs
	eventsToken.Store("rotated")
	t.Cleanup(func() { eventsToken.Store("tok") })
	p.Click("button")
	p.Wait(`!!window.__http && window.__http.status === 419`)
	if refused.Load() != 1 {
		t.Fatalf("refused %d", refused.Load())
	}
	eventsToken.Store("tok")
	p.Click("button")
	p.Wait(`document.querySelector("span").textContent.startsWith("seen req")`)
}
