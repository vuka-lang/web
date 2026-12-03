package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Layouts and guards (#164) end to end, over the real socket: the test
// app of hosttest's LayoutManifest — a site layout reading the page's
// title and count around a panel layout around the dashboard, an account
// page behind signed_in and owner, an admin page behind admin.

// newGuardHost is a test host whose components are LayoutManifest's and
// which answers the guard call.
func newGuardHost(t *testing.T) (*testHost, *hosttest.Guarded) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	g := hosttest.NewGuarded(hosttest.LayoutBehaviors(), hosttest.LayoutGuards())
	h := &testHost{Fake: g.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(g))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	return h, g
}

func callsOf(h *testHost) string {
	var ms []string
	for _, c := range h.Calls() {
		m := c.Method
		if m == "guard" {
			m += " " + c.Event
		}
		ms = append(ms, m)
	}
	return strings.Join(ms, ",")
}

// noRedirects is a client answering with a redirect rather than following
// it.
var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func getRaw(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	res, err := noRedirects.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func navigateTo(t *testing.T, ws *websocket.Conn, ref int, url string) live.ServerMessage {
	t.Helper()
	send(t, ws, map[string]any{"type": "navigate", "ref": ref, "url": url})
	for {
		m := must(t, ws)
		if m.Ref == ref {
			return m
		}
	}
}

func startGuarded(t *testing.T) (string, *testHost) {
	t.Helper()
	h, _ := newGuardHost(t)
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{
		"manifest": json.RawMessage(hosttest.LayoutManifest),
		"caps":     []string{"update", "guards", "layouts"},
	})
	if !reflect.DeepEqual(ready.Caps, []string{"update", "guards", "layouts"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	return base, h
}

// A page renders in its route's layouts, over HTTP and live: an event
// renders the chain again against the new state, the footer the site
// layout reads the count for appearing.
func TestEngineLayouts(t *testing.T) {
	base, h := startGuarded(t)
	code, page := get(t, base+"/")
	if code != 200 || !strings.Contains(page, `class="site"><header><h1>Dashboard</h1></header><main><section class="panel"><p class="dash">0<button class="inc"`) ||
		!strings.Contains(page, `</p></section></main></div><script`) {
		t.Fatalf("GET /: %d %s", code, page)
	}
	if code, page := get(t, base+"/bare"); code != 200 || strings.Contains(page, "site") || !strings.Contains(page, `class="dash">0<button`) {
		t.Fatalf("GET /bare: %d %s", code, page)
	}
	h.Reset()
	ws, html := join(t, base, "/")
	if !strings.Contains(html, `<body><div data-vk-id=`) || !strings.Contains(html, `<section class="panel">`) {
		t.Fatalf("join: %s", html)
	}
	id := instanceID(t, html)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Inc", "event": "click"})
	m := must(t, ws)
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="dash">1<button`) || !strings.Contains(m.Updates[0].HTML, `<footer>count 1</footer>`) ||
		!strings.Contains(m.Updates[0].HTML, `<h1>Dashboard</h1>`) {
		t.Fatalf("Inc: %+v", m)
	}
	if evs := h.CallsOf("event"); len(evs) != 1 || js(evs[0].State) != `{"count":0,"title":"Dashboard"}` {
		t.Fatalf("event: %+v", evs)
	}
}

// Guards run before the page renders, in order, each given the route,
// its component, the URL, its path parameters and the state the URL
// binds: a redirect is a 302, a refusal the error page at its status, a
// pass the page; the join runs them again, as a Go page's do.
func TestEngineGuardsHTTP(t *testing.T) {
	base, h := startGuarded(t)

	res, body := getRaw(t, base+"/accounts/7?user=ann")
	if res.StatusCode != 200 || !strings.Contains(body, `<h1>Account</h1></header><main><p class="account">account 7</p></main>`) {
		t.Fatalf("pass: %d %s", res.StatusCode, body)
	}
	if got := callsOf(h); got != "guard signed_in,guard owner,mount" {
		t.Fatalf("calls %s", got)
	}
	g := h.CallsOf("guard")[1]
	if g.Component != "Account" || g.URL != "/accounts/7?user=ann" || js(g.State) != `{"id":7}` || !reflect.DeepEqual(g.Params, map[string]string{"id": "7"}) {
		t.Fatalf("guard: %+v", g)
	}

	for _, tc := range []struct {
		path     string
		status   int
		location string
		body     string
		calls    string
	}{
		{"/accounts/7", 302, "/login?next=%2Faccounts%2F7", "", "guard signed_in"},
		{"/accounts/8?user=ann", 403, "", "not your account", "guard signed_in,guard owner"},
		{"/accounts/404?user=ann", 404, "", "no such account", "guard signed_in,guard owner"},
		{"/admin", 403, "", "Forbidden", "guard admin"},
		{"/accounts/x?user=ann", 404, "", "", ""},
	} {
		h.Reset()
		res, body := getRaw(t, base+tc.path)
		if res.StatusCode != tc.status || res.Header.Get("Location") != tc.location || !strings.Contains(body, tc.body) {
			t.Errorf("%s: %d %q %s", tc.path, res.StatusCode, res.Header.Get("Location"), body)
		}
		if got := callsOf(h); got != tc.calls {
			t.Errorf("%s: calls %s, want %s", tc.path, got, tc.calls)
		}
	}

	// a join runs the guards again before adopting the request's render
	h.Reset()
	join(t, base, "/accounts/7?user=ann")
	if got := callsOf(h); got != "guard signed_in,guard owner,mount,guard signed_in,guard owner" {
		t.Fatalf("join: calls %s", got)
	}
}

// A live navigation to a guarded page runs its guards: a redirect moves
// the page where the guard sends it, a refusal is the browser's to load
// (a redirect to the URL itself, which answers with the refusal), a pass
// mounts the page in its layouts.
func TestEngineGuardsNavigate(t *testing.T) {
	base, h := startGuarded(t)
	ws, _ := join(t, base, "/login")
	h.Reset()
	if m := navigateTo(t, ws, 2, "/accounts/7"); m.Type != live.Redirect || m.URL != "/login?next=%2Faccounts%2F7" {
		t.Fatalf("redirect: %+v", m)
	}
	if m := navigateTo(t, ws, 3, "/admin"); m.Type != live.Redirect || m.URL != "/admin" {
		t.Fatalf("refusal: %+v", m)
	}
	if got := callsOf(h); got != "guard signed_in,guard admin" {
		t.Fatalf("calls %s", got)
	}
	h.Reset()
	m := navigateTo(t, ws, 4, "/admin?user=admin")
	if m.Type != live.PatchMsg || m.Error != "" {
		t.Fatalf("pass: %+v", m)
	}
	// the old page's unmount is a notification, sent beside the reply
	waitFor(t, "the old page's unmount", func() bool { return strings.Count(callsOf(h), ",") >= 2 })
	if got := callsOf(h); got != "guard admin,unmount,mount" && got != "guard admin,mount,unmount" {
		t.Fatalf("calls %s", got)
	}
	b, _ := json.Marshal(m)
	if !strings.Contains(string(b), `admin`) {
		t.Fatalf("pass: %s", b)
	}
}

// A manifest whose routes name guards, from a host that didn't declare
// the guards cap, fails ready.
func TestEngineGuardsNeedCap(t *testing.T) {
	h, _ := newGuardHost(t)
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"manifest": json.RawMessage(hosttest.LayoutManifest), "caps": []string{"update"}}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `route /accounts/{id} names guards, and the host didn't declare the "guards" cap`) {
		t.Fatalf("ready: %#v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}
