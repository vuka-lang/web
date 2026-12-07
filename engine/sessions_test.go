package engine_test

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/engine"
)

// framework is a program's own session: an id and a token carried by a
// header (standing for the cookie its middleware reads), values in a map.
type framework struct {
	mu     sync.Mutex
	values map[string]any
}

type sessKey struct{}
type userKey struct{}

func (f *framework) ID(ctx context.Context) string {
	s, _ := ctx.Value(sessKey{}).(string)
	return s
}
func (f *framework) Token(ctx context.Context) string {
	if f.ID(ctx) == "" {
		return ""
	}
	return "tok-" + f.ID(ctx)
}
func (f *framework) Values(ctx context.Context) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]any{}
	for k, v := range f.values {
		out[k] = v
	}
	return out
}
func (f *framework) User(ctx context.Context) *engine.SessionUser {
	if u, _ := ctx.Value(userKey{}).(string); u != "" {
		return &engine.SessionUser{ID: u, Perms: []string{"posts.*"}, Record: map[string]any{"name": "Ada"}}
	}
	return nil
}
func (f *framework) Put(ctx context.Context, set map[string]any, del []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, v := range set {
		f.values[k] = v
	}
	for _, k := range del {
		delete(f.values, k)
	}
	return nil
}

// sessHost writes a session value on mount and shows who the visitor is and
// what the session holds.
type sessHost struct{ echoHost }

func (sessHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	seen := ""
	if req.Visitor != nil {
		seen = "id=" + req.Visitor.ID[:min(8, len(req.Visitor.ID))]
		if v, ok := req.Visitor.Values["seen"]; ok {
			seen += " seen=" + v.(string)
		}
	}
	return host.MountResult{
		State:   map[string]any{"msg": seen},
		Session: &host.SessionWrite{Set: map[string]any{"seen": "yes"}},
	}, nil
}

func newFramework(t *testing.T, f *framework, h host.HostBridge) (*engine.Engine, http.Handler) {
	t.Helper()
	e, err := engine.New(context.Background(), engine.Config{
		Manifest: manifest(t), Host: h, Caps: []string{"session"}, Sessions: f,
		Log: log.New(io.Discard, "", 0), ShutdownTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close(context.Background()) })
	// the program's middleware: its session id off a header
	return e, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id := r.Header.Get("X-Session"); id != "" {
			r = r.WithContext(context.WithValue(r.Context(), sessKey{}, id))
		}
		if u := r.Header.Get("X-User"); u != "" {
			r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
		}
		e.Handler().ServeHTTP(w, r)
	})
}

func get(t *testing.T, h http.Handler, session string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	if session != "" {
		req.Header.Set("X-Session", session)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// The engine sets no visitor cookie, sees the program's session as its
// visitor and keeps the host's session values in it.
func TestProgramSessionReplacesTheVisitorCookie(t *testing.T) {
	f := &framework{values: map[string]any{}}
	_, h := newFramework(t, f, sessHost{})
	res, body := get(t, h, "abcdef0123456789")
	if res.StatusCode != 200 {
		t.Fatalf("GET: %d\n%s", res.StatusCode, body)
	}
	for _, c := range res.Cookies() {
		t.Errorf("the engine set the cookie %s", c.Name)
	}
	if !strings.Contains(body, "id=") || strings.Contains(body, "id=abcdef01") {
		t.Fatalf("the visitor id isn't the session's hash:\n%s", body)
	}
	if f.values["seen"] != "yes" {
		t.Fatalf("the host's session write didn't reach the program's session: %v", f.values)
	}
	if !regexp.MustCompile(`data-vk-csrf="tok-abcdef0123456789"`).MatchString(body) {
		t.Fatalf("the page doesn't carry the program's CSRF token:\n%s", body)
	}
	_, body = get(t, h, "abcdef0123456789")
	if !strings.Contains(body, "seen=yes") {
		t.Fatalf("the session's values don't reach the host:\n%s", body)
	}
	// no session, no visitor, no cookie
	res, body = get(t, h, "")
	if res.StatusCode != 200 || len(res.Cookies()) != 0 || strings.Contains(body, "data-vk-csrf") {
		t.Fatalf("a request without the program's session: %d %v\n%s", res.StatusCode, res.Cookies(), body)
	}
}

// signHost asks to sign the visitor in: refused, the program signs users in.
type signHost struct{ echoHost }

func (signHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	return host.MountResult{State: map[string]any{"msg": "x"}, Session: &host.SessionWrite{SignOut: true}}, nil
}

func TestProgramSessionRefusesTheEnginesSignIn(t *testing.T) {
	_, h := newFramework(t, &framework{values: map[string]any{}}, signHost{})
	res, body := get(t, h, "abcdef0123456789")
	if res.StatusCode != 500 {
		t.Fatalf("a sign-out was applied: %d\n%s", res.StatusCode, body)
	}
}

// CloseSession ends the live pages of one session, and only those.
func TestCloseSessionClosesItsPages(t *testing.T) {
	e, h := newFramework(t, &framework{values: map[string]any{}}, echoHost{})
	srv := httptest.NewServer(h)
	defer srv.Close()
	join := func(session string) *websocket.Conn {
		req, _ := http.NewRequest("GET", srv.URL+"/", nil)
		req.Header.Set("X-Session", session)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		m := regexp.MustCompile(`data-vk-token="([^"]+)"`).FindSubmatch(b)
		if m == nil {
			t.Fatalf("no live token:\n%s", b)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		t.Cleanup(cancel)
		ws, _, err := websocket.Dial(ctx, strings.Replace(srv.URL, "http://", "ws://", 1)+"/_vuka/live?t="+string(m[1]), &websocket.DialOptions{HTTPHeader: http.Header{"X-Session": {session}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"join","ref":1,"v":2}`)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	a, b := join("session-a-aaaaaaaa"), join("session-b-bbbbbbbb")
	if n := e.CloseSession("session-a-aaaaaaaa"); n != 1 {
		t.Fatalf("CloseSession closed %d pages", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := a.Read(ctx); err == nil || websocket.CloseStatus(err) != 4001 {
		t.Fatalf("the closed session's page: %v", err)
	}
	pctx, pcancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer pcancel()
	if _, _, err := b.Read(pctx); err == nil && pctx.Err() == nil {
		t.Fatal("the other session's page got a message")
	} else if websocket.CloseStatus(err) != -1 {
		t.Fatalf("the other session's page was closed: %v", err)
	}
}

// loaderHost lets the identity cap on and reads the program's user in markup.
type loaderHost struct{ echoHost }

func (loaderHost) LoadUser(ctx context.Context, req host.LoadUserRequest) (host.LoadUserResult, error) {
	return host.LoadUserResult{}, nil
}

// {ctx.user} and ctx.can read the program's own sign-in.
func TestProgramSessionGivesCtxUser(t *testing.T) {
	m := map[string]any{
		"v": 0, "name": "echo",
		"routes": []any{map[string]any{"path": "/", "component": "Echo"}},
		"components": []any{map[string]any{
			"name": "Echo", "state": map[string]any{"msg": map[string]any{"kind": "string"}}, "events": []string{},
			"ir": map[string]any{
				"s": []string{`<main><p>`, `</p></main>`},
				"d": []any{map[string]any{"t": "v", "p": []string{"ctx", "user", "name"}, "esc": "text"}},
			},
		}},
	}
	mb, _ := json.Marshal(m)
	e, err := engine.New(context.Background(), engine.Config{Manifest: mb, Host: loaderHost{}, Caps: []string{"session", "identity"}, Sessions: &framework{values: map[string]any{}}, Log: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close(context.Background()) })
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), sessKey{}, "abcdef0123456789"))
		if u := r.Header.Get("X-User"); u != "" {
			r = r.WithContext(context.WithValue(r.Context(), userKey{}, u))
		}
		e.Handler().ServeHTTP(w, r)
	})
	for user, want := range map[string]string{"7": "<p>Ada</p>", "": "<p></p>"} {
		req := httptest.NewRequest("GET", "/", nil)
		if user != "" {
			req.Header.Set("X-User", user)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("user %q: %d\n%s", user, rec.Code, rec.Body)
		}
	}
}
