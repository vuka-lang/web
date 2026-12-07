package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live"
)

// eventsToken is the token the stand-in framework accepts.
var eventsToken atomic.Value

func init() { eventsToken.Store("tok") }

type markKey struct{}
type whoKey struct{}

// probe records the request an event ran under.
type probe struct {
	ui.Live
	seen string
}

func (p *probe) Hit(ctx context.Context) { p.seen = fmt.Sprint(ctx.Value(markKey{})) }
func (p *probe) Render() ui.Node {
	return ui.El("div", nil,
		ui.El("span", nil, ui.Text("seen "+p.seen)),
		ui.El("button", []ui.Attr{{Name: "onClick", Value: ui.On(p.Hit)}}, ui.Text("hit")))
}

// guarded is an app whose middleware stands for a framework's: it numbers
// each request, reads who it is from, and refuses a POST without its token.
func eventsApp(refused *atomic.Int32, opts ...Option) *App {
	var n atomic.Int32
	app := New(append([]Option{Only("none"), LiveEvents(),
		LiveIdentity(func(ctx context.Context) string { s, _ := ctx.Value(whoKey{}).(string); return s }),
		OptionFunc(func(a *App) {
			a.Use(func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && r.Header.Get("X-CSRF-TOKEN") != eventsToken.Load() {
						refused.Add(1)
						http.Error(w, `{"message":"CSRF token mismatch."}`, 419)
						return
					}
					ctx := context.WithValue(r.Context(), markKey{}, fmt.Sprintf("req%d", n.Add(1)))
					if c, err := r.Cookie("who"); err == nil {
						ctx = context.WithValue(ctx, whoKey{}, c.Value)
					}
					h.ServeHTTP(w, r.WithContext(ctx))
				})
			})
		})}, opts...)...)
	app.Live("/probe", &probe{})
	return app
}

// joinProbe opens a page's stream and joins it, the runtime's POSTs carrying
// the framework's token.
func joinProbe(t *testing.T, srv *httptest.Server, cookie string) (*sseConnTest, string) {
	t.Helper()
	var hdr []string
	if cookie != "" {
		hdr = []string{"Cookie", cookie}
	}
	_, tok := pageToken(t, srv, "/probe", hdr...)
	h := http.Header{}
	if cookie != "" {
		h.Set("Cookie", cookie)
	}
	c, res := dialSSE(t, srv, tok, h)
	if c == nil {
		t.Fatalf("stream: %d", res.StatusCode)
	}
	req, _ := http.NewRequest("POST", srv.URL+liveSocket+"?c="+c.id, strings.NewReader(`{"type":"join","ref":1}`))
	req.Header.Set("X-CSRF-TOKEN", "tok")
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != http.StatusNoContent {
		t.Fatalf("join: %v %v", r, err)
	}
	m := mustSSE(t, c)
	if m.Type != live.Render {
		t.Fatalf("join: %+v", m)
	}
	return c, m.HTML
}

func postEvent(t *testing.T, srv *httptest.Server, c *sseConnTest, m map[string]any, header http.Header) int {
	t.Helper()
	b, _ := json.Marshal(m)
	req, _ := http.NewRequest("POST", srv.URL+"/probe", bytes.NewReader(b))
	req.Header.Set(EventHeader, c.id)
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// An event is a POST on the page's URL: the app's middleware runs on it, the
// handler sees the request's context, and the reply comes down the stream.
func TestLiveEventsAreRequests(t *testing.T) {
	var refused atomic.Int32
	srv := httptest.NewServer(eventsApp(&refused).Handler())
	t.Cleanup(srv.Close)
	c, html := joinProbe(t, srv, "")
	page, _ := pageToken(t, srv, "/probe")
	if !strings.Contains(page, `data-vk-events="http"`) {
		t.Fatalf("the runtime isn't told events go over HTTP:\n%s", page)
	}
	ev := map[string]any{"type": "event", "ref": 2, "target": handlerOf(t, html, "click", 0), "event": "click"}

	if s := postEvent(t, srv, c, ev, http.Header{"X-Csrf-Token": {"nope"}}); s != 419 || refused.Load() != 1 {
		t.Fatalf("a POST the middleware refuses: %d (%d refused)", s, refused.Load())
	}
	if s := postEvent(t, srv, c, ev, http.Header{"X-Csrf-Token": {"tok"}}); s != http.StatusNoContent {
		t.Fatalf("the event's POST: %d", s)
	}
	m := mustSSE(t, c)
	if m.Type != live.PatchMsg || m.Ref != 2 || len(m.Updates) != 1 {
		t.Fatalf("patch: %+v", m)
	}
	// the join ran as req2 (the page's GET was req1 and the refused POST
	// never counted); the event's POST is later: its mark, not the join's
	got := m.Updates[0].HTML
	if !strings.Contains(got, "seen req") || strings.Contains(got, "seen req2<") || strings.Contains(got, "seen req1<") {
		t.Fatalf("the handler ran on the join's context, not the request's: %s", got)
	}
	// a POST to the runtime's own route still works (the fallback)
	ev["ref"] = 3
	b, _ := json.Marshal(ev)
	req, _ := http.NewRequest("POST", srv.URL+liveSocket+"?c="+c.id, bytes.NewReader(b))
	req.Header.Set("X-CSRF-TOKEN", "tok")
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != http.StatusNoContent {
		t.Fatalf("POST %s: %v %v", liveSocket, r, err)
	}
	mustSSE(t, c)
}

// An event from another visitor than the page's join (the session changed)
// closes the page, which loads again.
func TestLiveEventFromAnotherVisitorReloads(t *testing.T) {
	var refused atomic.Int32
	srv := httptest.NewServer(eventsApp(&refused).Handler())
	t.Cleanup(srv.Close)
	c, html := joinProbe(t, srv, "who=ann")
	ev := map[string]any{"type": "event", "ref": 2, "target": handlerOf(t, html, "click", 0), "event": "click"}
	if s := postEvent(t, srv, c, ev, http.Header{"X-Csrf-Token": {"tok"}, "Cookie": {"who=bob"}}); s != http.StatusConflict {
		t.Fatalf("an event from another visitor: %d", s)
	}
	if code, _ := closedSSE(t, c); code != int(closeReload) {
		t.Fatalf("close: %d", code)
	}
}
