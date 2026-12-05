package hostengine

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Rate limits (#229): a route, an endpoint, an API prefix or a raw prefix
// may declare a "limit", and [server.ratelimit] gives the app one — the
// engine then admits rate (+ burst) requests of one client per fixed
// window and refuses the rest with 429 and Retry-After before the host
// hears of them, as it decides a gate. A counter is one store.Incr per
// request: with the memory store an in-process add, on a shared store
// (redis, db) one atomic command every engine of the app shares, so
// replicas enforce one budget together. The window rides the counter's
// key (scope, client, window index), so a window that passed is simply
// never read again.
//
// Who a counter counts (Limit.Key): the signed-in user — the bearer
// credential's, else who the visitor's session is signed in as, one store
// read memoized per request, never a host call — and the client address
// (web.ClientIP: X-Forwarded-For from a trusted proxy only) when nobody
// is, or always with key "ip". A store that can't be reached lets the
// request through, logged, as the login throttle does.
//
// What is counted: the app's routes — pages' renders, endpoints, raw
// requests — each against the most specific limit: its own, else a
// covering API prefix's, else the app's. The engine's own routes, static
// assets, uploads, health and metrics are never counted. A route's limit
// with "events" counts the page's live events against the same budget as
// its renders; an event refused is an error reply, the page keeping its
// state.

// The [server.ratelimit] keys, read as the other [server] settings are
// (serversettings.go).
const (
	keyLimitRate  = "server.ratelimit.rate"
	keyLimitBurst = "server.ratelimit.burst"
	keyLimitPer   = "server.ratelimit.per"
)

// limits enforces the app's rate limits on one store.
type limits struct {
	st   store.Store
	app  *host.Limit // [server.ratelimit]; nil: none
	logf func(format string, args ...any)
	now  func() time.Time
}

// newLimits enforces on st; app is the app-wide limit, if any.
func newLimits(st store.Store, app *host.Limit, logf func(string, ...any)) *limits {
	return &limits{st: st, app: app, logf: logf, now: time.Now}
}

// parseRateLimit is --ratelimit's value: "rate", "rate+burst",
// "rate[+burst]/window" (600, 600+50, 600+50/1m), or "off" for no
// app-wide limit whatever the configuration says.
func parseRateLimit(s string) (*host.Limit, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") {
		return nil, nil
	}
	bad := func() error {
		return fmt.Errorf(`--ratelimit %q: "rate", "rate+burst" or "rate[+burst]/window" (600, 600+50, 600+50/1m), or "off"`, s)
	}
	rest, per := s, ""
	if i := strings.IndexByte(s, '/'); i >= 0 {
		rest, per = s[:i], s[i+1:]
	}
	rateS, burstS := rest, ""
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		rateS, burstS = rest[:i], rest[i+1:]
	}
	rate, err := strconv.Atoi(rateS)
	if err != nil || rate < 1 {
		return nil, bad()
	}
	l := &host.Limit{Rate: rate}
	if burstS != "" {
		if l.Burst, err = strconv.Atoi(burstS); err != nil || l.Burst < 0 {
			return nil, bad()
		}
	}
	if per != "" {
		d, err := time.ParseDuration(per)
		if err != nil || d < time.Second || d > time.Hour {
			return nil, bad()
		}
		l.Per = d.String()
	}
	return l, nil
}

// limitSetting is the app's rate limit: the --ratelimit flag when set,
// else [server.ratelimit]; nil without a rate.
func limitSetting(cfg Config, hosted bool) (*host.Limit, error) {
	if cfg.RateLimit != "" {
		return parseRateLimit(cfg.RateLimit)
	}
	if !hosted {
		return nil, nil
	}
	num := func(key string) (int64, bool, error) {
		v, ok, err := setting(key, reflect.TypeFor[int64]())
		if err != nil || !ok {
			return 0, ok, err
		}
		return v.(int64), true, nil
	}
	rate, rateSet, err := num(keyLimitRate)
	if err != nil {
		return nil, err
	}
	burst, burstSet, err := num(keyLimitBurst)
	if err != nil {
		return nil, err
	}
	v, perSet, err := setting(keyLimitPer, reflect.TypeFor[time.Duration]())
	if err != nil {
		return nil, err
	}
	if !rateSet {
		if burstSet || perSet {
			key := keyLimitBurst
			if perSet {
				key = keyLimitPer
			}
			return nil, fmt.Errorf("%s is set (%s) and %s isn't: the rate says how many requests a window admits — set it, or remove the table", key, settingFrom(key, false, ""), keyLimitRate)
		}
		return nil, nil
	}
	if rate < 1 {
		return nil, fmt.Errorf("%s is %d (%s): a limit admits at least 1 request per window", keyLimitRate, rate, settingFrom(keyLimitRate, false, ""))
	}
	if burst < 0 {
		return nil, fmt.Errorf("%s is %d (%s): extra requests a window admits, 0 or more", keyLimitBurst, burst, settingFrom(keyLimitBurst, false, ""))
	}
	l := &host.Limit{Rate: int(rate), Burst: int(burst)}
	if perSet {
		per := v.(time.Duration)
		if per < time.Second || per > time.Hour {
			return nil, fmt.Errorf("%s is %s (%s): a window is 1s to 1h", keyLimitPer, per, settingFrom(keyLimitPer, false, ""))
		}
		l.Per = per.String()
	}
	return l, nil
}

// resolve is the limit a request answers to and its counter's scope:
// declared (its own, else a covering API prefix's — what the caller
// hands in), else the app's; nil for none.
func (l *limits) resolve(declared *host.Limit, scope string) (*host.Limit, string) {
	if declared != nil {
		return declared, scope
	}
	if l == nil || l.app == nil {
		return nil, ""
	}
	return l.app, "app"
}

// apiLimit is the limit of the longest API prefix covering path with one;
// nil for none.
func apiLimit(m *host.Manifest, path string) (*host.Limit, string) {
	var best *host.API
	bestLen := -1
	for _, a := range m.API {
		if a == nil || a.Limit == nil || !a.Covers(path) {
			continue
		}
		if len(a.Prefix) > bestLen {
			best, bestLen = a, len(a.Prefix)
		}
	}
	if best == nil {
		return nil, ""
	}
	return best.Limit, "a:" + best.Prefix
}

// take counts one request of client against scope's limit: 0 admitted,
// else how long until its window turns over. A store that fails admits,
// logged.
func (l *limits) take(ctx context.Context, scope, client string, lim *host.Limit) time.Duration {
	win := lim.Window()
	ms := win.Milliseconds()
	idx := l.now().UnixMilli() / ms
	key := store.Key("rl:", scope+"|"+client+"|"+strconv.FormatInt(idx, 10))
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	n, err := l.st.Incr(tctx, key, 2*win)
	if err != nil {
		if l.logf != nil {
			l.logf("hostengine: counting a request on the store: %v", err)
		}
		return 0
	}
	if n <= int64(lim.Cap()) {
		return 0
	}
	return time.UnixMilli((idx + 1) * ms).Sub(l.now())
}

// client is who a request counts as: "u:" the signed-in user, else "i:"
// the client address — the address alone for a limit keyed "ip". An
// event without a request falls back to its live session, fb.
func (l *limits) client(ctx context.Context, r *http.Request, lim *host.Limit, fb string) string {
	vc := visitorOf(ctx)
	if !lim.ByIP() && vc != nil {
		if uid := vc.limitUser(ctx); uid != "" {
			return "u:" + uid
		}
	}
	if r == nil && vc != nil {
		r = vc.r
	}
	if r != nil {
		return "i:" + web.ClientIP(r)
	}
	return "s:" + fb
}

// limitUser is who the request is signed in as, for its counter: the
// bearer credential's user, else who the session is signed in as — one
// store read, memoized, never a host call. "" for anonymous, or a store
// that couldn't say (the address counts then).
func (vc *visitorCtx) limitUser(ctx context.Context) string {
	if vc.bearer != nil {
		vc.bearer.mu.Lock()
		uid := vc.bearer.uid
		vc.bearer.mu.Unlock()
		return uid
	}
	key := vc.current()
	if key == "" {
		return ""
	}
	st := &vc.ident
	st.mu.Lock()
	if st.done && st.key == key {
		uid := st.uid
		st.mu.Unlock()
		return uid
	}
	st.mu.Unlock()
	if vc.v == nil {
		return ""
	}
	vc.mu.Lock()
	if vc.limKey == key {
		uid := vc.limUID
		vc.mu.Unlock()
		return uid
	}
	vc.mu.Unlock()
	uid, err := vc.v.signedIn(ctx, key)
	if err != nil {
		return ""
	}
	vc.mu.Lock()
	vc.limKey, vc.limUID = key, uid
	vc.mu.Unlock()
	return uid
}

// tooMany is the 429 a refused request answers: Retry-After on w when
// there is one, the wait in the message.
func (l *limits) tooMany(ctx context.Context, w http.ResponseWriter, scope string, wait time.Duration) error {
	after := retryAfter(wait)
	if w != nil {
		w.Header().Set("Retry-After", strconv.Itoa(after))
	}
	web.NoteRequest(ctx, web.RequestNote{Section: "Limits", Name: "Rate", Value: fmt.Sprintf("%s: refused for %ds", scopeName(scope), after), Refused: true})
	return &web.Error{Status: http.StatusTooManyRequests, Message: fmt.Sprintf("too many requests; try again in %ds", after)}
}

// scopeName says whose limit refused, for the toolbar's note.
func scopeName(scope string) string {
	if scope == "app" {
		return "the app's limit"
	}
	if len(scope) > 2 {
		switch scope[0] {
		case 'p':
			return "the page's limit"
		case 'e':
			return "the endpoint's limit"
		case 'a':
			return "the prefix's limit (" + scope[2:] + ")"
		case 'w':
			return "the prefix's limit (" + scope[2:] + ")"
		}
	}
	return "a limit"
}

// request counts one HTTP request: nil admitted, else the 429 (Retry-After
// set on w).
func (l *limits) request(ctx context.Context, w http.ResponseWriter, r *http.Request, scope string, declared *host.Limit) error {
	if l == nil {
		return nil
	}
	lim, sc := l.resolve(declared, scope)
	if lim == nil {
		return nil
	}
	wait := l.take(ctx, sc, l.client(ctx, r, lim, ""), lim)
	if wait <= 0 {
		return nil
	}
	return l.tooMany(ctx, w, sc, wait)
}

// page counts a page's render: as request, Retry-After on the page's
// response.
func (l *limits) page(ctx context.Context, path string, declared *host.Limit) error {
	if l == nil || declared == nil && l.app == nil {
		return nil
	}
	rq := web.Request(ctx)
	// a live join or navigation re-runs the page render over the socket
	// (X-Vuka-Live); it is not a fresh page load, and its events count on
	// their own — count only the browser's HTTP load.
	if rq != nil && rq.Header.Get("X-Vuka-Live") != "" {
		return nil
	}
	return l.request(ctx, web.ResponseWriter(ctx), rq, "p:"+path, declared)
}

// hasEventLimits reports whether any route's limit counts events.
func hasEventLimits(m *host.Manifest) bool {
	for _, r := range m.Routes {
		if r.Limit != nil && r.Limit.Events {
			return true
		}
	}
	return false
}

// limitedBridge counts a page's live events against its route's limit
// (Limit.Events) before the host hears of them.
type limitedBridge struct {
	host.HostBridge
	l     *limits
	route func(path string) (string, *host.Limit) // the matched route's pattern and limit (host.App.RouteLimit)
}

func (b limitedBridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	if err := b.gate(ctx, req.Session); err != nil {
		return host.StateResult{}, err
	}
	return b.HostBridge.Event(ctx, req)
}

// gate counts one event of the page at ctx's URL when its route's limit
// says events do: the counter the route's renders spend (one pattern,
// every URL of the route).
func (b limitedBridge) gate(ctx context.Context, session string) error {
	u := ui.PageURL(ctx)
	if u == nil {
		return nil
	}
	pat, lim := b.route(u.Path)
	if lim == nil || !lim.Events {
		return nil
	}
	scope := "p:" + pat
	wait := b.l.take(ctx, scope, b.l.client(ctx, nil, lim, session), lim)
	if wait <= 0 {
		return nil
	}
	return b.l.tooMany(ctx, nil, scope, wait)
}

// The other optional calls pass through, as the engine's bridge wrappers
// pass them.

func (b limitedBridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	return update(ctx, b.HostBridge, req)
}

func (b limitedBridge) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	return change(ctx, b.HostBridge, req)
}

func (b limitedBridge) Context(ctx context.Context, req host.ContextRequest) (host.ContextResult, error) {
	return contextCall(ctx, b.HostBridge, req)
}

func (b limitedBridge) Cron(ctx context.Context, req hostproto.CronRequest) error {
	return cronCall(ctx, b.HostBridge, req)
}

func (b limitedBridge) Load(ctx context.Context, req host.LoadRequest) (host.StateResult, error) {
	return load(ctx, b.HostBridge, req)
}

func (b limitedBridge) Choices(ctx context.Context, req host.ChoicesRequest) (host.ChoicesResult, error) {
	return choices(ctx, b.HostBridge, req)
}

func (b limitedBridge) Guard(ctx context.Context, req host.GuardRequest) (host.GuardResult, error) {
	return guard(ctx, b.HostBridge, req)
}

func (b limitedBridge) Request(ctx context.Context, req host.Request) (host.Response, error) {
	return request(ctx, b.HostBridge, req)
}

func (b limitedBridge) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	return requestRaw(ctx, b.HostBridge, req)
}
