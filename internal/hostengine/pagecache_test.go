package hostengine

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The page cache (#202) end to end over real sockets: a cached page's
// loads, joins and endpoint hits make no host call; ttl, cache_purge and a
// publish on a tag make the next load mount; a personal page is kept per
// visitor; flash messages never ride a cached page; development keeps
// nothing.

const cacheManifest = `{"v":0,"name":"shop",
 "context":[{"name":"cart","fields":["n"],"personal":true}],
 "routes":[
  {"path":"/","component":"Counter","cache":{"ttl":60,"tags":["counts"]}},
  {"path":"/me","component":"Me","cache":{"ttl":60}},
  {"path":"/short","component":"Short","cache":{"ttl":0.3}},
  {"path":"/flashy","component":"Flashy","cache":{"ttl":60}},
  {"path":"/plain","component":"Plain"}],
 "endpoints":[
  {"method":"GET","path":"/api/items","cache":{"ttl":60,"tags":["items"]}},
  {"method":"GET","path":"/api/vary","cache":{"ttl":60}},
  {"method":"POST","path":"/api/flash"}],
 "components":[
  {"name":"Counter","events":["Add"],"state":{"count":{"kind":"int"},"step":{"kind":"int","url":"step"}},
   "ir":{"s":["<main><p class=\"count\">","</p><p class=\"step\">","</p><ul class=\"flash\">","</ul><button","></button></main>"],"d":[
    {"t":"v","p":["count"],"esc":"text"},{"t":"v","p":["step"],"esc":"text"},
    {"t":"for","over":["messages"],"as":"m","tree":{"s":["<li>","</li>"],"d":[{"t":"v","p":["m","text"],"esc":"text"}]}},
    {"t":"send","event":"Add"}]}},
  {"name":"Me","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<main><p class=\"m\">","</p><p class=\"cart\">","</p></main>"],"d":[{"t":"v","p":["m"],"esc":"text"},{"t":"v","p":["cart","n"],"esc":"text"}]}},
  {"name":"Short","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<p class=\"m\">","</p>"],"d":[{"t":"v","p":["m"],"esc":"text"}]}},
  {"name":"Flashy","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<p class=\"m\">","</p>"],"d":[{"t":"v","p":["m"],"esc":"text"}]}},
  {"name":"Plain","events":[],"state":{"m":{"kind":"int"}},
   "ir":{"s":["<p class=\"m\">","</p>"],"d":[{"t":"v","p":["m"],"esc":"text"}]}}]}`

// cacheHost answers cacheManifest's calls, numbering its mounts (a page
// shows the mount it got) and counting every call.
type cacheHost struct {
	*hosttest.Fake
	mu     sync.Mutex
	counts map[string]int // by "mount Counter", "context cart", "request GET /api/items", …
	mounts int
}

var (
	_ host.ContextBridge = (*cacheHost)(nil)
	_ host.RequestBridge = (*cacheHost)(nil)
)

func (h *cacheHost) count(what string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[what]
}

// calls is how many calls of any method the host answered.
func (h *cacheHost) calls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.counts {
		n += c
	}
	return n
}

func (h *cacheHost) note(what string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.counts[what]++
	return h.counts[what]
}

func (h *cacheHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	h.note("mount " + req.Component)
	h.mu.Lock()
	h.mounts++
	n := h.mounts
	h.mu.Unlock()
	switch req.Component {
	case "Counter":
		return host.MountResult{State: map[string]any{"count": n * 100, "step": req.State["step"]}}, nil
	case "Flashy":
		return host.MountResult{State: map[string]any{"m": n}, Flash: []host.Flash{{Level: "info", Text: "Welcome"}}}, nil
	}
	return host.MountResult{State: map[string]any{"m": n}}, nil
}

func (h *cacheHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	h.note("event " + req.Event)
	st := req.State
	c, _ := st["count"].(float64)
	s, _ := st["step"].(float64)
	st["count"] = c + s
	return host.StateResult{State: st}, nil
}

func (h *cacheHost) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	h.note("info " + req.Topic)
	return host.StateResult{State: req.State}, nil
}

func (h *cacheHost) Unmount(ctx context.Context, req host.UnmountRequest) error {
	h.note("unmount " + req.Component)
	return nil
}

func (h *cacheHost) Context(_ context.Context, req host.ContextRequest) (host.ContextResult, error) {
	n := h.note("context " + req.Name)
	return host.ContextResult{Values: map[string]any{"n": n}}, nil
}

func (h *cacheHost) Request(_ context.Context, req host.Request) (host.Response, error) {
	n := h.note("request " + req.Method + " " + req.Endpoint)
	switch req.Endpoint {
	case "/api/items":
		return host.Response{Body: &host.Body{Kind: host.BodyJSON, Data: json.RawMessage(fmt.Sprintf(`{"n":%d,"q":%q}`, n, url.Values(req.Query).Get("q")))}}, nil
	case "/api/vary":
		return host.Response{Headers: map[string]string{"Vary": "Accept"}, Body: &host.Body{Kind: host.BodyJSON, Data: json.RawMessage(fmt.Sprintf(`{"n":%d}`, n))}}, nil
	}
	return host.Response{Status: http.StatusSeeOther, Headers: map[string]string{"Location": "/"}, Flash: []host.Flash{{Level: "success", Text: "Posted"}}}, nil
}

// startCache runs the engine over a cacheHost with cfg; the host's end of
// the socket calls the engine (cache_purge, publish).
func startCache(t *testing.T, cfg Config, caps ...string) (string, *cacheHost, *hostproto.Conn) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ch := &cacheHost{Fake: hosttest.NewFake(nil), counts: map[string]int{}}
	h := &testHost{Fake: ch.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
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
		pc := hostproto.New(c, hostproto.Serve(ch))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	if caps == nil {
		caps = []string{"session", "context", "endpoints", "flash", "cache"}
	}
	base, pc, _, _ := startEngineReady(t, h, cfg, map[string]any{"manifest": json.RawMessage(cacheManifest), "caps": caps})
	return base, ch, pc
}

var (
	countRe = regexp.MustCompile(`<p class="count">(\d+)</p>`)
	mRe     = regexp.MustCompile(`<p[^>]*class="m">(\d+)</p>`)
	cartRe  = regexp.MustCompile(`<p class="cart">(\d+)</p>`)
)

func grab(t *testing.T, re *regexp.Regexp, html string) string {
	t.Helper()
	m := re.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no %s in %s", re, html)
	}
	return m[1]
}

// A cached page's loads by any visitor, its live join and the
// instance's unmount make no host call; its first event reaches the host
// with the cached state. Another URL parameter is another entry, and an
// uncached page mounts every time.
func TestPageCacheZeroHostCalls(t *testing.T) {
	base, ch, _ := startCache(t, Config{})
	a, b := newBrowser(t, base), newBrowser(t, base)

	_, first := a.do("GET", "/?step=2")
	if ch.count("mount Counter") != 1 || grab(t, countRe, first) != "100" {
		t.Fatalf("the first load mounts: %d mounts, %s", ch.count("mount Counter"), first)
	}
	before := ch.calls()
	for i, br := range []*browser{a, b, a, b} {
		res, page := br.do("GET", "/?step=2")
		if res.StatusCode != 200 || grab(t, countRe, page) != "100" || !tokenRe.MatchString(page) {
			t.Fatalf("load %d: %d %s", i, res.StatusCode, page)
		}
	}
	ws, html := b.join("/?step=2")
	if grab(t, countRe, html) != "100" {
		t.Fatalf("the join renders the cached mount: %s", html)
	}
	if n := ch.calls() - before; n != 0 {
		t.Fatalf("cached loads and a join made %d host calls, want 0: %v", n, ch.counts)
	}

	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Add", "event": "click"})
	m := must(t, ws)
	if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `<p class="count">102</p>`) {
		t.Fatalf("Add on the cached instance: %s", js(m))
	}
	if ch.count("event Add") != 1 {
		t.Fatalf("the event reached the host %d times", ch.count("event Add"))
	}
	ws.Close(1000, "")
	time.Sleep(200 * time.Millisecond)
	if n := ch.count("unmount Counter"); n != 0 {
		t.Fatalf("the host was sent %d unmounts of an instance it never mounted", n)
	}

	if _, page := a.do("GET", "/?step=3"); grab(t, countRe, page) != "200" || ch.count("mount Counter") != 2 {
		t.Fatalf("another URL parameter is another entry: %d mounts, %s", ch.count("mount Counter"), page)
	}
	if _, page := a.do("GET", "/?step=2&utm=x"); grab(t, countRe, page) != "100" {
		t.Fatalf("a query parameter the page binds no field from is the same entry: %s", page)
	}
	a.do("GET", "/plain")
	a.do("GET", "/plain")
	if n := ch.count("mount Plain"); n != 2 {
		t.Fatalf("an uncached page mounted %d times in 2 loads", n)
	}
}

// The ttl ends an entry; cache_purge and a publish on a tag drop it; the
// next load mounts.
func TestPageCacheExpiryAndPurge(t *testing.T) {
	base, ch, pc := startCache(t, Config{})
	a := newBrowser(t, base)

	a.do("GET", "/short")
	a.do("GET", "/short")
	if n := ch.count("mount Short"); n != 1 {
		t.Fatalf("two loads within the ttl: %d mounts", n)
	}
	time.Sleep(350 * time.Millisecond)
	if _, page := a.do("GET", "/short"); ch.count("mount Short") != 2 || grab(t, mRe, page) != "2" {
		t.Fatalf("after the ttl: %d mounts, %s", ch.count("mount Short"), page)
	}

	a.do("GET", "/")
	var res purgeResult
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"other"}}, &res); err != nil || res.Purged != 0 {
		t.Fatalf("purging another tag: %+v, %v", res, err)
	}
	a.do("GET", "/")
	if n := ch.count("mount Counter"); n != 1 {
		t.Fatalf("another tag's purge dropped the entry: %d mounts", n)
	}
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"counts"}}, &res); err != nil || res.Purged != 1 {
		t.Fatalf("cache_purge counts: %+v, %v", res, err)
	}
	a.do("GET", "/")
	if n := ch.count("mount Counter"); n != 2 {
		t.Fatalf("after cache_purge: %d mounts, want 2", n)
	}

	if err := pc.Call(context.Background(), "publish", map[string]any{"topic": "counts", "data": 1}, nil); err != nil {
		t.Fatal(err)
	}
	a.do("GET", "/")
	if n := ch.count("mount Counter"); n != 3 {
		t.Fatalf("after a publish on counts: %d mounts, want 3", n)
	}

	// no tags: every entry
	a.do("GET", "/short")
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{}, &res); err != nil || res.Purged < 2 {
		t.Fatalf("cache_purge of everything: %+v, %v", res, err)
	}
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{""}}, &res); err == nil || !strings.Contains(err.Error(), "tags[0] is empty") {
		t.Fatalf("an empty tag: %v", err)
	}
}

// cache_purge needs the cap; the caches work without it.
func TestPageCachePurgeNeedsCap(t *testing.T) {
	base, ch, pc := startCache(t, Config{}, "session", "context", "endpoints")
	a := newBrowser(t, base)
	a.do("GET", "/")
	a.do("GET", "/")
	if n := ch.count("mount Counter"); n != 1 {
		t.Fatalf("%d mounts", n)
	}
	err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"counts"}}, nil)
	if err == nil || !strings.Contains(err.Error(), `didn't declare the "cache" cap`) {
		t.Fatalf("cache_purge without the cap: %v", err)
	}
}

// A page reading a personal variable of the host's is kept per visitor:
// two browsers, two entries, each with its own variable's value; each
// browser's next load makes no call.
func TestPageCachePerVisitor(t *testing.T) {
	base, ch, _ := startCache(t, Config{})
	a, b := newBrowser(t, base), newBrowser(t, base)

	_, pa := a.do("GET", "/me")
	_, pb := b.do("GET", "/me")
	if ch.count("mount Me") != 2 || ch.count("context cart") != 2 {
		t.Fatalf("two visitors: %v", ch.counts)
	}
	before := ch.calls()
	_, pa2 := a.do("GET", "/me")
	_, pb2 := b.do("GET", "/me")
	if n := ch.calls() - before; n != 0 {
		t.Fatalf("each visitor's second load made %d host calls: %v", n, ch.counts)
	}
	strip := func(p string) string { return tokenRe.ReplaceAllString(p, "") }
	if strip(pa) != strip(pa2) || strip(pb) != strip(pb2) || grab(t, mRe, pa) == grab(t, mRe, pb) {
		t.Fatalf("each visitor keeps their own entry:\na %s\na %s\nb %s\nb %s", pa, pa2, pb, pb2)
	}
	if grab(t, cartRe, pa) == grab(t, cartRe, pb) {
		t.Fatalf("each visitor's own cart: %s / %s", pa, pb)
	}
}

// Flash messages are the visitor's, read per load: one flashed before a
// cached page's load shows once to that visitor, never to another or on
// the next load; a mount that flashes is never kept.
func TestPageCacheFlash(t *testing.T) {
	base, ch, _ := startCache(t, Config{})
	a, b := newBrowser(t, base), newBrowser(t, base)
	a.do("GET", "/")

	if res, _ := a.do("POST", "/api/flash"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST: %d", res.StatusCode)
	}
	if _, page := a.do("GET", "/"); !strings.Contains(page, "<li>Posted</li>") {
		t.Fatalf("a's next load shows a's flash: %s", page)
	}
	if _, page := b.do("GET", "/"); strings.Contains(page, "Posted") {
		t.Fatalf("b's load shows a's flash: %s", page)
	}
	if _, page := a.do("GET", "/"); strings.Contains(page, "Posted") {
		t.Fatalf("the flash showed twice: %s", page)
	}
	if n := ch.count("mount Counter"); n != 1 {
		t.Fatalf("%d mounts", n)
	}

	a.do("GET", "/flashy")
	b.do("GET", "/flashy")
	if n := ch.count("mount Flashy"); n != 2 {
		t.Fatalf("a mount that flashes was kept: %d mounts in 2 loads", n)
	}
}

// A cached endpoint's response is the host's once: later hits carry the
// same body and ETag with no call, a matching If-None-Match is a 304, the
// query is part of the key, a purge of its tag calls the host again, and
// a response that varies is never kept.
func TestPageCacheEndpoint(t *testing.T) {
	base, ch, pc := startCache(t, Config{})
	client := newBrowser(t, base).c
	client.Get(base + "/plain") // the visitor's cookie: a first response sets it, no-store
	hit := func(path, inm string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", base+path, nil)
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	r1, b1 := hit("/api/items?q=a", "")
	etag := r1.Header.Get("ETag")
	if r1.StatusCode != 200 || b1 != `{"n":1,"q":"a"}` || etag == "" || r1.Header.Get("Cache-Control") != "no-cache" || r1.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("the first hit: %d %q %v", r1.StatusCode, b1, r1.Header)
	}
	r2, b2 := hit("/api/items?q=a", "")
	if b2 != b1 || r2.Header.Get("ETag") != etag || ch.count("request GET /api/items") != 1 {
		t.Fatalf("the second hit: %q %v, %d requests", b2, r2.Header, ch.count("request GET /api/items"))
	}
	r3, b3 := hit("/api/items?q=a", etag)
	if r3.StatusCode != http.StatusNotModified || b3 != "" || ch.count("request GET /api/items") != 1 {
		t.Fatalf("If-None-Match: %d %q", r3.StatusCode, b3)
	}
	if _, b := hit("/api/items?q=b", ""); b != `{"n":2,"q":"b"}` {
		t.Fatalf("another query: %q", b)
	}
	req, _ := http.NewRequest("HEAD", base+"/api/items?q=a", nil)
	if res, err := client.Do(req); err != nil || res.StatusCode != 200 || res.Header.Get("ETag") != etag || ch.count("request GET /api/items") != 2 {
		t.Fatalf("HEAD: %v %v", res, err)
	}
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"items"}}, nil); err != nil {
		t.Fatal(err)
	}
	if r, b := hit("/api/items?q=a", etag); r.StatusCode != 200 || b != `{"n":3,"q":"a"}` || r.Header.Get("ETag") == etag {
		t.Fatalf("after the purge: %d %q %v", r.StatusCode, b, r.Header)
	}

	hit("/api/vary", "")
	if r, _ := hit("/api/vary", ""); ch.count("request GET /api/vary") != 2 || r.Header.Get("ETag") == "" {
		t.Fatalf("a response that varies was kept: %d requests, %v", ch.count("request GET /api/vary"), r.Header)
	}
}

// Development keeps no cache: every load mounts, every hit calls the host.
func TestPageCacheDev(t *testing.T) {
	base, ch, _ := startCache(t, Config{Dev: true})
	a := newBrowser(t, base)
	a.do("GET", "/")
	a.do("GET", "/")
	get(t, base+"/api/items")
	get(t, base+"/api/items")
	if ch.count("mount Counter") != 2 || ch.count("request GET /api/items") != 2 {
		t.Fatalf("development: %v", ch.counts)
	}
}

// The entries cap: past MaxCacheEntries the oldest go.
func TestPageCacheEvicts(t *testing.T) {
	pc := &pageCache{now: time.Now, entries: map[string]*cacheEntry{}, order: list.New(), tags: map[string]map[string]bool{}, vars: map[string]map[string]bool{}, flights: map[string]chan struct{}{}}
	for i := 0; i < MaxCacheEntries+10; i++ {
		pc.put(fmt.Sprint(i), i, time.Minute, []string{"t"}, "")
	}
	if pc.len() != MaxCacheEntries || pc.get("0") != nil || pc.get("9") != nil || pc.get("10") == nil {
		t.Fatalf("%d entries", pc.len())
	}
	if n := pc.purge("t"); n != MaxCacheEntries || pc.len() != 0 || len(pc.tags) != 0 {
		t.Fatalf("purge: %d, %d left", n, pc.len())
	}
}

// A cached page's deferred groups load from the cache too: the second
// visitor's join makes no mount and no load but the failed one's, which
// is never kept.
func TestPageCacheDeferred(t *testing.T) {
	h, dh := newDeferHost(t, nil)
	m := strings.Replace(dashManifest, `"component": "Dash"}`, `"component": "Dash", "cache": {"ttl": 60}}`, 1)
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
	base, _, _, _ := startEngineReady(t, h, Config{Manifest: p}, map[string]any{"caps": []string{"deferred"}})
	want := []string{`<li>A-1</li><li>A-2</li>`, `<p class="stats">3 open</p>`, `<p role="alert">alerts are down</p>`}
	for i := range 2 {
		ws, _ := join(t, base, "/")
		patchesUntil(t, func() live.ServerMessage { return must(t, ws) }, want...)
		ws.CloseNow()
		loads := map[string]int{}
		for _, s := range dh.spans() {
			loads[s.group]++
		}
		if n := len(dh.CallsOf("mount")); n != 1 || loads["orders"] != 1 || loads["stats"] != 1 || loads["alerts"] != i+1 {
			t.Fatalf("join %d: %d mounts, loads %v", i, n, loads)
		}
	}
}
