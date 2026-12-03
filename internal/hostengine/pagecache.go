package hostengine

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The page cache (#202, vuka-lang/vuka docs/design/host-engine.md, "The
// page cache"): a route or a GET endpoint whose manifest entry declares a
// cache has what the host answered kept in the engine's memory, and later
// hits answered from it with no host call, until the entry's ttl passes or
// a purge names one of its tags.
//
// A page's entry is its mount's result, keyed by the route and the state
// its URL bound — and by the visitor when the page is personal
// (host.Manifest.CachedPerVisitor). Every load still renders, per request:
// only the host's answer is kept, so the engine's per-request parts —
// the live token, csrfToken, the visitor's flash messages — are never
// cached into a page. The cached mount seeds the instance's state, so a
// live join on a cached page costs no host call either: the host first
// hears of the instance at its first event (a host holds nothing between
// calls, so an instance it never mounted is like any other), and is never
// sent the unmount of an instance it didn't mount. The page's context
// calls and deferred loads are kept the same way, each by its own inputs:
// a variable by its name and the page's URL (and the visitor for a
// personal one), a load by its group and the state it loads from.
//
// A result that isn't only state is never kept — a mount that flashes,
// writes the session, tracks presence; a response that isn't a plain 200
// — and the next hit calls the host again. A purge is the host's
// cache_purge call (the "cache" cap), a publish on a topic one of the
// entry's tags names, or, for variables, a result refreshing them.
// Entries live in the engine's memory alone: an engine's restart drops
// them, and engines don't share them. Development (--dev) keeps none.

// MaxCacheEntries caps the cache's entries; past it the oldest go first.
const MaxCacheEntries = 10000

// pageCache is the app's cache: its entries, by key, in the order they
// were made, and the tags and variables they are found by.
type pageCache struct {
	m      *host.Manifest
	routes map[string]*cachedRoute // by route path
	byComp map[string]*cachedRoute // a component's, when one cached route renders it
	eps    map[string]*host.Cache  // by "GET /path"
	match  atomic.Pointer[func(path string) (host.Route, map[string]string, bool)]
	now    func() time.Time
	obs    *observer // its hits and misses counted (observe.go); nil: not

	mu      sync.Mutex
	entries map[string]*cacheEntry
	order   *list.List
	tags    map[string]map[string]bool // tag → keys
	vars    map[string]map[string]bool // variable → keys
	flights map[string]chan struct{}
}

type cachedRoute struct {
	route      host.Route
	perVisitor bool
}

type cacheEntry struct {
	key     string
	val     any
	expires time.Time
	tags    []string
	vr      string // the variable it keeps a value of; ""
	at      *list.Element
}

// newPageCache is the cache of m's declared caches; nil when it declares
// none.
func newPageCache(m *host.Manifest) *pageCache {
	pc := &pageCache{m: m, routes: map[string]*cachedRoute{}, byComp: map[string]*cachedRoute{}, eps: map[string]*host.Cache{},
		now: time.Now, entries: map[string]*cacheEntry{}, order: list.New(), tags: map[string]map[string]bool{},
		vars: map[string]map[string]bool{}, flights: map[string]chan struct{}{}}
	renders := map[string]int{}
	for _, r := range m.Routes {
		renders[r.Component]++
	}
	for _, r := range m.Routes {
		if r.Cache == nil {
			continue
		}
		cr := &cachedRoute{route: r, perVisitor: m.CachedPerVisitor(r)}
		pc.routes[r.Path] = cr
		if renders[r.Component] == 1 {
			pc.byComp[r.Component] = cr
		}
	}
	for _, e := range m.Endpoints {
		if e.Cache != nil {
			pc.eps[e.Method+" "+e.Path] = e.Cache
		}
	}
	if len(pc.routes) == 0 && len(pc.eps) == 0 {
		return nil
	}
	return pc
}

// declaresCache counts m's routes and endpoints declaring a cache.
func declaresCache(m *host.Manifest) (routes, endpoints int) {
	for _, r := range m.Routes {
		if r.Cache != nil {
			routes++
		}
	}
	for _, e := range m.Endpoints {
		if e.Cache != nil {
			endpoints++
		}
	}
	return routes, endpoints
}

// bind gives the cache its app's route matching, once the app is built.
func (pc *pageCache) bind(ha *host.App) {
	f := ha.RouteOf
	pc.match.Store(&f)
}

// route is the cached route rendering the page at rawURL; nil when it
// declares no cache.
func (pc *pageCache) route(rawURL string) *cachedRoute {
	f := pc.match.Load()
	if f == nil {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	r, _, ok := (*f)(u.Path)
	if !ok {
		return nil
	}
	return pc.routes[r.Path]
}

// get is the live entry under key, nil when there is none.
func (pc *pageCache) get(key string) *cacheEntry {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.live(key)
}

// live is the entry under key when its ttl hasn't passed; pc.mu held.
func (pc *pageCache) live(key string) *cacheEntry {
	e := pc.entries[key]
	if e != nil && !pc.now().Before(e.expires) {
		pc.drop(e)
		return nil
	}
	return e
}

// fill is the value under key: a live entry's (a hit), else call's, of
// which keep makes what is kept for ttl with tags — a copy no caller
// shares — or says nothing may be. Callers missing the same key at once
// wait for the first one's call and take what it kept; when it kept
// nothing, each calls the host itself. A hit's value is the entry's own,
// which the caller copies before handing it on.
func (pc *pageCache) fill(key string, ttl time.Duration, tags []string, vr string, call func() (any, error), keep func(any) (any, bool)) (val any, hit bool, err error) {
	defer func() { pc.obs.cacheResult(pageCacheKind, hit) }() // observe.go
	pc.mu.Lock()
	if e := pc.live(key); e != nil {
		pc.mu.Unlock()
		return e.val, true, nil
	}
	if wait, flying := pc.flights[key]; flying {
		pc.mu.Unlock()
		<-wait
		if e := pc.get(key); e != nil {
			return e.val, true, nil
		}
		val, err := call()
		return val, false, err
	}
	done := make(chan struct{})
	pc.flights[key] = done
	pc.mu.Unlock()
	defer func() {
		pc.mu.Lock()
		delete(pc.flights, key)
		pc.mu.Unlock()
		close(done)
	}()
	val, err = call()
	if err == nil {
		if kept, ok := keep(val); ok {
			pc.put(key, kept, ttl, tags, vr)
		}
	}
	return val, false, err
}

// put keeps val under key for ttl.
func (pc *pageCache) put(key string, val any, ttl time.Duration, tags []string, vr string) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if old := pc.entries[key]; old != nil {
		pc.drop(old)
	}
	for len(pc.entries) >= MaxCacheEntries {
		pc.evict()
	}
	e := &cacheEntry{key: key, val: val, expires: pc.now().Add(ttl), tags: tags, vr: vr}
	e.at = pc.order.PushBack(e)
	pc.entries[key] = e
	for _, t := range tags {
		if pc.tags[t] == nil {
			pc.tags[t] = map[string]bool{}
		}
		pc.tags[t][key] = true
	}
	if vr != "" {
		if pc.vars[vr] == nil {
			pc.vars[vr] = map[string]bool{}
		}
		pc.vars[vr][key] = true
	}
}

// evict makes room: the expired entries go, else the oldest; pc.mu held.
func (pc *pageCache) evict() {
	now := pc.now()
	n := 0
	for _, e := range pc.entries {
		if !now.Before(e.expires) {
			pc.drop(e)
			n++
		}
	}
	if n == 0 {
		if front := pc.order.Front(); front != nil {
			pc.drop(front.Value.(*cacheEntry))
		}
	}
}

// drop removes e; pc.mu held.
func (pc *pageCache) drop(e *cacheEntry) {
	delete(pc.entries, e.key)
	pc.order.Remove(e.at)
	for _, t := range e.tags {
		delete(pc.tags[t], e.key)
		if len(pc.tags[t]) == 0 {
			delete(pc.tags, t)
		}
	}
	if e.vr != "" {
		delete(pc.vars[e.vr], e.key)
		if len(pc.vars[e.vr]) == 0 {
			delete(pc.vars, e.vr)
		}
	}
}

// purge drops the entries tagged with any of tags, every entry when none
// is given, and returns how many went.
func (pc *pageCache) purge(tags ...string) int {
	if pc == nil {
		return 0
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	n := 0
	if len(tags) == 0 {
		n = len(pc.entries)
		for _, e := range pc.entries {
			pc.drop(e)
		}
		return n
	}
	for _, t := range tags {
		for key := range pc.tags[t] {
			if e := pc.entries[key]; e != nil {
				pc.drop(e)
				n++
			}
		}
	}
	return n
}

// refreshed drops the values kept of the variables a result refreshes:
// their processors run again on the next load too.
func (pc *pageCache) refreshed(names []string) {
	if len(names) == 0 {
		return
	}
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for _, n := range names {
		for key := range pc.vars[n] {
			if e := pc.entries[key]; e != nil {
				pc.drop(e)
			}
		}
	}
}

// len is how many entries the cache holds, expired ones among them.
func (pc *pageCache) len() int {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return len(pc.entries)
}

// canonical is v's JSON, maps' members sorted: a key's part.
func canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "\x00unkeyable"
	}
	return string(b)
}

// visitorKey is a key's visitor part: a digest of the visitor's id,
// session values and user, so a change to any of them is another entry;
// "" for no visitor (a host without the session cap, whose calls carry
// none).
func visitorPart(v *host.Visitor) string {
	if v == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(canonical([]any{v.ID, v.Values, v.User})))
	return hex.EncodeToString(sum[:16])
}

// pageURLKey is rawURL as a key's part: its path and its query, sorted.
func pageURLKey(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if q := u.Query(); len(q) > 0 {
		return u.Path + "?" + q.Encode()
	}
	return u.Path
}

// stateOnly reports whether a result carries nothing but what an entry
// keeps (its state, streams and topics): another field — flash, a session
// write, presence, a refresh, a push, field errors, or one a later
// protocol adds — makes it one visitor's moment, never kept.
func stateOnly(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && (string(b) == `{"state":null}` || string(b) == `{}`)
}

// cacheBridge is the bridge answering cached pages from pc: it sits
// between the visitor's bridge (which fills the visitor a key may need)
// and the tracker, so a mount from the cache is never the host's.
type cacheBridge struct {
	*tracker
	pc   *pageCache
	mine sync.Map // the sessions mounted from the cache
}

func (b *cacheBridge) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	cr := b.pc.route(req.URL)
	if cr == nil {
		return b.tracker.Mount(ctx, req)
	}
	key := "m\x00" + cr.route.Path + "\x00" + canonical(req.State)
	if cr.perVisitor {
		key += "\x00" + visitorPart(req.Visitor)
	}
	val, hit, err := b.pc.fill(key, cr.route.Cache.Duration(), cr.route.Cache.Tags, "", func() (any, error) {
		return b.tracker.Mount(ctx, req)
	}, func(v any) (any, bool) {
		r := v.(host.MountResult)
		rest := r
		rest.State, rest.Subscribe, rest.Streams = nil, nil, nil
		return copyMount(r), stateOnly(rest)
	})
	res, _ := val.(host.MountResult)
	if err != nil || !hit {
		return res, err // the host's own: the entry, if kept, is a copy
	}
	b.mine.Store(req.Session, true)
	return copyMount(res), nil
}

// copyMount is a kept mount's result the instance may own: its state and
// streams copied, so no instance shares a map with the entry.
func copyMount(r host.MountResult) host.MountResult {
	out := host.MountResult{Subscribe: slices.Clone(r.Subscribe)}
	if st, err := host.Canon(r.State); err == nil {
		out.State, _ = st.(map[string]any)
	}
	if len(r.Streams) > 0 {
		b, _ := json.Marshal(r.Streams)
		json.Unmarshal(b, &out.Streams)
	}
	return out
}

func (b *cacheBridge) Unmount(ctx context.Context, req host.UnmountRequest) error {
	if _, ok := b.mine.LoadAndDelete(req.Session); ok {
		return nil // the host never mounted it
	}
	return b.tracker.Unmount(ctx, req)
}

func (b *cacheBridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	res, err := b.tracker.Event(ctx, req)
	b.pc.refreshed(res.Refresh)
	return res, err
}

func (b *cacheBridge) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	res, err := b.tracker.Info(ctx, req)
	b.pc.refreshed(res.Refresh)
	return res, err
}

func (b *cacheBridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	res, err := b.tracker.Update(ctx, req)
	b.pc.refreshed(res.Refresh)
	return res, err
}

func (b *cacheBridge) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	res, err := b.tracker.Change(ctx, req)
	b.pc.refreshed(res.Refresh)
	return res, err
}

// Context keeps a cached page's variable by its name and the page's URL,
// and the visitor for a personal one.
func (b *cacheBridge) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	cr := b.pc.route(req.URL)
	if cr == nil {
		return b.tracker.Context(ctx, req)
	}
	key := "c\x00" + req.Name + "\x00" + pageURLKey(req.URL)
	if v := b.pc.m.Vars()[req.Name]; v != nil && v.Personal {
		key += "\x00" + visitorPart(req.Visitor)
	}
	val, hit, err := b.pc.fill(key, cr.route.Cache.Duration(), cr.route.Cache.Tags, req.Name, func() (any, error) {
		return b.tracker.Context(ctx, req)
	}, func(v any) (any, bool) { return copyContext(v.(host.ContextResult)), true })
	res, _ := val.(host.ContextResult)
	if err != nil || !hit {
		return res, err
	}
	return copyContext(res), nil
}

func copyContext(r host.ContextResult) host.ContextResult {
	vals, _ := host.Canon(r.Values)
	m, _ := vals.(map[string]any)
	return host.ContextResult{Values: m}
}

// Load keeps a cached page's deferred group by the state it loads from:
// a load carries no visitor, so its result is the state's alone.
func (b *cacheBridge) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	cr := b.pc.byComp[req.Component]
	if cr == nil {
		return b.tracker.Load(ctx, req)
	}
	key := "l\x00" + req.Component + "\x00" + req.Group + "\x00" + canonical(req.State)
	val, hit, err := b.pc.fill(key, cr.route.Cache.Duration(), cr.route.Cache.Tags, "", func() (any, error) {
		return b.tracker.Load(ctx, req)
	}, func(v any) (any, bool) {
		r := v.(host.StateResult)
		rest := r
		rest.State, rest.Subscribe, rest.Streams = nil, nil, nil
		return copyLoad(r), stateOnly(rest)
	})
	res, _ := val.(host.StateResult)
	if err != nil || !hit {
		return res, err
	}
	return copyLoad(res), nil
}

func copyLoad(r host.StateResult) host.StateResult {
	out := host.StateResult{}
	if st, err := host.Canon(r.State); err == nil {
		out.State, _ = st.(map[string]any)
	}
	if len(r.Streams) > 0 {
		bs, _ := json.Marshal(r.Streams)
		json.Unmarshal(bs, &out.Streams)
	}
	return out
}

// Request answers a cached GET endpoint from its entry: keyed by the path
// and the query, and the visitor when its cache is personal. Only a plain
// 200 is kept: no session write, no flash, no Vary, nothing the host
// marked private or no-store.
func (b *cacheBridge) Request(ctx context.Context, req host.Request) (host.Response, error) {
	c := b.pc.eps[req.Method+" "+req.Endpoint]
	if c == nil || req.Method != "GET" {
		return b.tracker.Request(ctx, req)
	}
	key := "e\x00" + req.Endpoint + "\x00" + pageURLKey(req.URL)
	if c.Personal {
		key += "\x00" + visitorPart(req.Visitor)
	}
	val, hit, err := b.pc.fill(key, c.Duration(), c.Tags, "", func() (any, error) {
		return b.tracker.Request(ctx, req)
	}, func(v any) (any, bool) {
		r := v.(host.Response)
		r.Headers = maps.Clone(r.Headers)
		return r, keepResponse(r)
	})
	res, _ := val.(host.Response)
	if err != nil || !hit {
		return res, err
	}
	res.Headers = maps.Clone(res.Headers) // the body is bytes no one writes to
	return res, nil
}

// keepResponse reports whether a response may be kept: a 200 with no
// session write, no flash, no Vary, and no Cache-Control saying no-store
// or private.
func keepResponse(r host.Response) bool {
	if r.Status != 0 && r.Status != http.StatusOK || !r.Session.Empty() || len(r.Flash) > 0 {
		return false
	}
	for name, v := range r.Headers {
		switch strings.ToLower(name) {
		case "vary":
			return false
		case "cache-control":
			lv := strings.ToLower(v)
			if strings.Contains(lv, "no-store") || strings.Contains(lv, "private") {
				return false
			}
		}
	}
	r.Status, r.Headers, r.Body = 0, nil, nil
	return stateOnly(r)
}

// serveRevalidated writes a cached endpoint's 200 as a static file is
// written: an ETag (the host's, else a hash of the body), Cache-Control
// no-cache unless the host set one, and a 304 when the request's
// If-None-Match matches. False, writing nothing, for any other response,
// which the endpoint writes as it always does.
func serveRevalidated(w http.ResponseWriter, r *http.Request, res host.Response) (bool, error) {
	if res.Status != 0 && res.Status != http.StatusOK || res.Body == nil {
		return false, nil
	}
	rec := &recorder{h: http.Header{}}
	if err := writeResponse(rec, res); err != nil {
		return true, err
	}
	h := w.Header()
	for k, vs := range rec.h {
		if k == "Content-Length" {
			continue
		}
		h[k] = vs
	}
	if h.Get("ETag") == "" {
		sum := sha256.Sum256(rec.body.Bytes())
		h.Set("ETag", `"`+base64.RawURLEncoding.EncodeToString(sum[:9])+`"`)
	}
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(rec.body.Bytes()))
	return true, nil
}

// recorder keeps what writeResponse writes.
type recorder struct {
	h      http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) WriteHeader(status int)      { r.status = status }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

// pageCache is the bridge serving m's cached pages around t, and their
// cache: nil when m declares none, or in development, which keeps none
// (as a Go app's development serves its frontend's files uncached) and
// says so once.
func (e *engine) pageCache(m *host.Manifest, t *tracker) (host.HostBridge, *pageCache) {
	if e.cfg.Dev {
		if r, ep := declaresCache(m); r+ep > 0 {
			e.logf("cache: development keeps no page cache: %d routes and %d endpoints declare one, and every load calls the host", r, ep)
		}
		return nil, nil
	}
	pc := newPageCache(m)
	if pc == nil {
		return nil, nil
	}
	return &cacheBridge{tracker: t, pc: pc}, pc
}

// cache_purge's params and result.
type purgeParams struct {
	Tags []string `json:"tags"`
}

type purgeResult struct {
	Purged int `json:"purged"`
}

// cachePurge is the host's cache_purge call: the entries tagged with any
// of its tags dropped, every entry when it names none. It needs the
// "cache" cap; with no cache (none declared, or development) it drops
// nothing.
func cachePurge(pc *pageCache, caps hostproto.Caps, params json.RawMessage) (any, error) {
	if !caps.Cache {
		return nil, &host.Error{Code: "unknown_method", Message: "cache_purge: the host didn't declare the \"cache\" cap"}
	}
	var p purgeParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	for i, t := range p.Tags {
		if t == "" {
			return nil, &host.Error{Code: "bad_params", Message: fmt.Sprintf("cache_purge: tags[%d] is empty", i)}
		}
	}
	return purgeResult{Purged: pc.purge(p.Tags...)}, nil
}
