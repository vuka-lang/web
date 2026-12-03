package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
)

// The engine's store (#226) with the real command: engine processes, each
// with its host, configured as a host SDK configures them — [server]
// store (and relay, live_key) declared in the manifest, set by the
// environment. A sign-in and a token outlive an engine's restart on a
// shared store (redis, db) and not on memory; two engines on one Redis
// share a sign-in, a token and the login throttle, a sign-out, a revoke
// and a refresh on one reach the next call on the other, and a cron tick
// runs once.

const storeManifest = `{"v":0,"name":"st",
 "config":[{"section":"server","fields":{"addr":"string","relay":"string","live_key":"string","replicas":"int","store":"string"},"from":"the test"},
           {"section":"db","fields":{"url":"string"},"from":"the test"}],
 "routes":[{"path":"/","component":"Plain"}],
 "components":[{"name":"Plain","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<p class=\"m\">","</p>"],"d":[{"t":"v","p":["m"],"esc":"text"}]}}],
 "endpoints":[
  {"method":"POST","path":"/signin"},{"method":"POST","path":"/login"},{"method":"POST","path":"/signout"},
  {"method":"POST","path":"/token"},{"method":"POST","path":"/revoke"},{"method":"POST","path":"/refresh"},
  {"method":"POST","path":"/set"},
  {"method":"GET","path":"/me"},{"method":"GET","path":"/secret","auth":{"require":"user"}}],
 "identity":{"user_cache":"1h","throttle":{"per_login":3,"per_ip":50,"window":"15m"},"failed_login_time":"-1s"},
 "crons":[{"name":"beat","spec":"@every 1s"}]}`

// storeHost signs users in at /signin?u=, checks passwords ("right") at
// /login, issues tokens at /token?u=, revokes and refreshes users, and
// answers /me with the visitor it got.
type storeHost struct {
	pc *hostproto.Conn

	mu    sync.Mutex
	perms map[string][]string
	ticks []string
}

func (h *storeHost) Mount(_ context.Context, req host.MountRequest) (host.MountResult, error) {
	st := maps.Clone(req.State)
	if st == nil {
		st = map[string]any{}
	}
	st["m"] = 1
	return host.MountResult{State: st}, nil
}

func (h *storeHost) Event(_ context.Context, req host.EventRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (h *storeHost) Info(_ context.Context, req host.InfoRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (h *storeHost) Unmount(context.Context, host.UnmountRequest) error { return nil }

func (h *storeHost) LoadUser(_ context.Context, req host.LoadUserRequest) (host.LoadUserResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.perms[req.ID]
	if !ok {
		return host.LoadUserResult{}, nil
	}
	return host.LoadUserResult{User: map[string]any{"id": req.ID}, Perms: p}, nil
}

func (h *storeHost) Cron(_ context.Context, req hostproto.CronRequest) error {
	h.mu.Lock()
	h.ticks = append(h.ticks, req.Tick)
	h.mu.Unlock()
	return nil
}

func (h *storeHost) Request(ctx context.Context, req host.Request) (host.Response, error) {
	q := func(k string) string {
		if vs := req.Query[k]; len(vs) > 0 {
			return vs[0]
		}
		return ""
	}
	js := func(v any) host.Response {
		b, _ := json.Marshal(v)
		return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: b}}
	}
	switch req.Method + " " + req.Endpoint {
	case "POST /signin":
		return host.Response{Status: 204, Session: &host.SessionWrite{Set: map[string]any{"cart": 3}, SignIn: &host.SignIn{User: q("u")}}}, nil
	case "POST /set":
		return host.Response{Status: 204, Session: &host.SessionWrite{Set: map[string]any{q("k"): q("v")}}}, nil
	case "POST /login":
		ok := q("pw") == "right"
		w := &host.SessionWrite{Login: &host.LoginAttempt{Login: q("login"), User: "7", OK: ok}}
		if ok {
			w.SignIn = &host.SignIn{User: "7"}
			return host.Response{Status: 204, Session: w}, nil
		}
		return host.Response{Status: 401, Session: w}, nil
	case "POST /signout":
		return host.Response{Status: 204, Session: &host.SessionWrite{SignOut: true}}, nil
	case "POST /token":
		var tr host.IssueTokenResult
		if err := h.pc.Call(ctx, "issue_token", host.IssueTokenRequest{User: q("u"), Name: "cli"}, &tr); err != nil {
			return host.Response{}, err
		}
		return js(map[string]any{"token": tr.Token}), nil
	case "POST /revoke":
		return host.Response{Status: 204}, h.pc.Call(ctx, "revoke_user", host.RevokeUserRequest{ID: q("u")}, nil)
	case "POST /refresh":
		h.mu.Lock()
		h.perms[q("u")] = strings.Split(q("perms"), ",")
		h.mu.Unlock()
		return host.Response{Status: 204}, h.pc.Call(ctx, "refresh_user", host.RefreshUserRequest{ID: q("u")}, nil)
	case "GET /me", "GET /secret":
		return js(req.Visitor), nil
	}
	return host.Response{Status: 404}, nil
}

func (h *storeHost) cronTicks() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ticks)
}

// storeProc is an engine process with a storeHost.
type storeProc struct {
	base   string
	host   *storeHost
	kill   func()
	exited chan struct{}
}

func startStore(t *testing.T, env ...string) (*storeProc, error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	cmd := engineCmd(t, "--host-sock", sock, "--addr", "127.0.0.1:0")
	for _, kv := range cmd.Env {
		if !strings.HasPrefix(kv, "SERVER_") && !strings.HasPrefix(kv, "DB_") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &storeProc{host: &storeHost{perms: map[string][]string{"7": {"a"}, "8": {"a"}}}, exited: make(chan struct{})}
	go func() { cmd.Wait(); close(p.exited) }()
	p.kill = func() {
		cmd.Process.Kill()
		<-p.exited
	}
	t.Cleanup(p.kill)
	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	hc := hostproto.New(nc, hostproto.Serve(p.host))
	p.host.pc = hc
	t.Cleanup(func() { hc.Close() })
	var ready struct{ Addr string }
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := hc.Call(ctx, "ready", map[string]any{"manifest": json.RawMessage(storeManifest), "caps": []string{"session", "identity", "endpoints", "crons"}}, &ready); err != nil {
		return p, err
	}
	p.base = "http://" + ready.Addr
	return p, nil
}

// visit is a client's call: its status, the cookie it was given and body.
type visit struct {
	code   int
	cookie string
	body   string
}

// call sends method path to base with the cookie (vk_visitor) and bearer
// token given, as a same-origin browser or an API client.
func call(t *testing.T, base, method, path, cookie, bearer string) visit {
	t.Helper()
	req, _ := http.NewRequest(method, base+path, nil)
	if method != "GET" {
		req.Header.Set("Origin", base)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if cookie != "" {
		req.Header.Set("Cookie", "vk_visitor="+cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Accept", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	v := visit{code: res.StatusCode, body: string(b)}
	for _, c := range res.Cookies() {
		if c.Name == "vk_visitor" {
			v.cookie = c.Value
		}
	}
	return v
}

// who is /me's visitor's user id ("" anonymous) and values.
func who(t *testing.T, base, cookie, bearer string) (string, map[string]any) {
	t.Helper()
	r := call(t, base, "GET", "/me", cookie, bearer)
	if r.code != 200 {
		return fmt.Sprintf("<%d>", r.code), nil
	}
	var v host.Visitor
	if err := json.Unmarshal([]byte(r.body), &v); err != nil {
		t.Fatalf("/me: %s", r.body)
	}
	if v.User == nil {
		return "", v.Values
	}
	return v.User.ID, v.Values
}

// signIn signs a new visitor in as uid on p: its cookie.
func signIn(t *testing.T, p *storeProc, uid string) string {
	t.Helper()
	first := call(t, p.base, "GET", "/me", "", "")
	r := call(t, p.base, "POST", "/signin?u="+uid, first.cookie, "")
	if r.code != 204 || r.cookie == "" || r.cookie == first.cookie {
		t.Fatalf("sign-in: %+v", r)
	}
	return r.cookie
}

func issue(t *testing.T, p *storeProc, uid string) string {
	t.Helper()
	r := call(t, p.base, "POST", "/token?u="+uid, "", "")
	var out struct{ Token string }
	if json.Unmarshal([]byte(r.body), &out); out.Token == "" {
		t.Fatalf("token: %+v", r)
	}
	return out.Token
}

const storeLiveKey = "0123456789abcdef0123456789abcdef"

// The backends a restart is tried on: memory, the fake Redis, a SQLite
// file, and PostgreSQL when VUKA_TEST_POSTGRES_URL names a database.
func restartBackends(t *testing.T) map[string][]string {
	srv, err := redisfake.Start("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	db := "sqlite:///" + filepath.Join(t.TempDir(), "app.db")
	out := map[string][]string{
		"memory": {},
		"redis":  {"SERVER_STORE=redis", "SERVER_RELAY=" + srv.URL(), "SERVER_LIVE_KEY=" + storeLiveKey},
		"sqlite": {"SERVER_STORE=db", "DB_URL=" + db},
	}
	if pg := os.Getenv("VUKA_TEST_POSTGRES_URL"); pg != "" {
		clearStoreTable(t, pg)
		out["postgres"] = []string{"SERVER_STORE=db", "DB_URL=" + pg}
	}
	return out
}

func clearStoreTable(t *testing.T, url string) {
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.Exec("DELETE FROM vuka_store WHERE k LIKE 'vuka:st:%'")
}

// A restart keeps a sign-in (and the session's values) and a token on a
// shared store; on memory it loses both.
func TestCommandStoreRestart(t *testing.T) {
	for name, env := range restartBackends(t) {
		t.Run(name, func(t *testing.T) {
			a, err := startStore(t, env...)
			if err != nil {
				t.Fatalf("ready: %v", err)
			}
			cookie := signIn(t, a, "7")
			tok := issue(t, a, "8")
			if u, vals := who(t, a.base, cookie, ""); u != "7" || vals["cart"] != 3.0 {
				t.Fatalf("before the restart: %q %v", u, vals)
			}
			if u, _ := who(t, a.base, "", tok); u != "8" {
				t.Fatalf("the token before the restart: %q", u)
			}
			a.kill()

			b, err := startStore(t, env...)
			if err != nil {
				t.Fatalf("ready again: %v", err)
			}
			u, vals := who(t, b.base, cookie, "")
			tu, _ := who(t, b.base, "", tok)
			if name == "memory" {
				if u != "" || len(vals) != 0 || tu != "<401>" {
					t.Fatalf("memory kept a sign-in (%q %v) or a token (%q) across a restart", u, vals, tu)
				}
				return
			}
			if u != "7" || vals["cart"] != 3.0 {
				t.Fatalf("the sign-in after the restart: %q %v", u, vals)
			}
			if tu != "8" {
				t.Fatalf("the token after the restart: %q", tu)
			}
			if r := call(t, b.base, "GET", "/secret", cookie, ""); r.code != 200 {
				t.Fatalf("a gated endpoint after the restart: %d", r.code)
			}
		})
	}
}

// Two engines on one Redis share a sign-in, a token and the throttle;
// what one does to a user reaches the other's next call; a cron's tick
// runs on one of them.
func TestCommandStoreShared(t *testing.T) {
	srv, err := redisfake.Start("pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	env := []string{"SERVER_STORE=redis", "SERVER_RELAY=" + srv.URL(), "SERVER_LIVE_KEY=" + storeLiveKey, "SERVER_REPLICAS=2"}
	a, err := startStore(t, env...)
	if err != nil {
		t.Fatalf("a's ready: %v", err)
	}
	b, err := startStore(t, env...)
	if err != nil {
		t.Fatalf("b's ready: %v", err)
	}

	// a sign-in on a is one on b; a value b sets, a reads
	cookie := signIn(t, a, "7")
	if u, _ := who(t, b.base, cookie, ""); u != "7" {
		t.Fatalf("b reads a's sign-in as %q", u)
	}
	if r := call(t, b.base, "POST", "/set?k=theme&v=dark", cookie, ""); r.code != 204 {
		t.Fatalf("b's write: %+v", r)
	}
	if _, vals := who(t, a.base, cookie, ""); vals["theme"] != "dark" || vals["cart"] != 3.0 {
		t.Fatalf("a reads b's write as %v", vals)
	}

	// a token a issued, b takes
	tok := issue(t, a, "8")
	if u, _ := who(t, b.base, "", tok); u != "8" {
		t.Fatalf("b reads a's token as %q", u)
	}

	// the throttle: failures on a and b count together, and lock both
	anon := call(t, a.base, "GET", "/me", "", "").cookie
	for i, p := range []*storeProc{a, b, a} {
		if r := call(t, p.base, "POST", "/login?login=ann&pw=wrong", anon, ""); r.code != 401 {
			t.Fatalf("failure %d: %+v", i, r)
		}
	}
	if r := call(t, b.base, "POST", "/login?login=ANN&pw=right", anon, ""); r.code != 429 {
		t.Fatalf("b let a login a's and b's failures throttled: %+v", r)
	}

	// refresh_user on a: b's next call loads the user afresh (the hosts
	// share the app's data: b's has the new perms too)
	b.host.mu.Lock()
	b.host.perms["7"] = []string{"a", "b"}
	b.host.mu.Unlock()
	if r := call(t, a.base, "POST", "/refresh?u=7&perms=a,b", "", ""); r.code != 204 {
		t.Fatalf("refresh: %+v", r)
	}
	var v host.Visitor
	json.Unmarshal([]byte(call(t, b.base, "GET", "/me", cookie, "").body), &v)
	if v.User == nil || !slices.Equal(v.User.Perms, []string{"a", "b"}) {
		t.Fatalf("b's user after a's refresh: %+v", v.User)
	}

	// sign-out on b: a's next call is anonymous, its gate refuses
	if r := call(t, b.base, "POST", "/signout", cookie, ""); r.code != 204 {
		t.Fatalf("sign-out: %+v", r)
	}
	if u, _ := who(t, a.base, cookie, ""); u != "" {
		t.Fatalf("a after b's sign-out: %q", u)
	}
	if r := call(t, a.base, "GET", "/secret", cookie, ""); r.code != 401 {
		t.Fatalf("a's gate after b's sign-out: %d", r.code)
	}

	// revoke_user on b: a's sessions and tokens of the user end
	again := signIn(t, a, "8")
	if u, _ := who(t, b.base, again, ""); u != "8" {
		t.Fatalf("b reads a's second sign-in as %q", u)
	}
	if r := call(t, b.base, "POST", "/revoke?u=8", "", ""); r.code != 204 {
		t.Fatalf("revoke: %+v", r)
	}
	if u, _ := who(t, a.base, again, ""); u != "" {
		t.Fatalf("a's session after b's revoke: %q", u)
	}
	if u, _ := who(t, a.base, "", tok); u != "<401>" {
		t.Fatalf("a's token after b's revoke: %q", u)
	}
	if u, _ := who(t, a.base, "", issue(t, a, "8")); u != "8" {
		t.Fatal("a token issued after the revoke doesn't sign in")
	}

	// crons: every second's tick runs on one engine
	time.Sleep(3500 * time.Millisecond)
	ta, tb := a.host.cronTicks(), b.host.cronTicks()
	seen := map[string]bool{}
	for _, tick := range append(ta, tb...) {
		if seen[tick] {
			t.Fatalf("tick %s ran twice: a %v, b %v", tick, ta, tb)
		}
		seen[tick] = true
	}
	if len(seen) < 3 {
		t.Fatalf("ticks: a %v, b %v", ta, tb)
	}
}

// The store's settings fail ready, saying what to set.
func TestCommandStoreSettings(t *testing.T) {
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{[]string{"SERVER_STORE=redis"}, `server.store is "redis", and no server.relay is set`},
		{[]string{"SERVER_STORE=db"}, `server.store is "db", and the app's [db] sets no url`},
		{[]string{"SERVER_STORE=disk"}, `server.store is "disk": memory (the default), redis`},
	} {
		if _, err := startStore(t, tc.env...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: ready: %v", tc.env, err)
		}
	}
}
