package hostengine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/loginthrottle"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Identity (#180): under the "identity" cap the engine signs a host
// app's visitors in, as a Go app's auth module signs its users in — the
// same rules, the host standing for the app's Users:
//
//   - The sign-in lives in the visitor's session: a result's session
//     write "sign_in" loads the user afresh (load_user, auth's loadFresh),
//     gives the session a new id and cookie, its values kept, and closes
//     the old session's live pages (auth.SignIn); "sign_out" ends the
//     session — values and sign-in — begins a new one, drops the user's
//     cached copy and moves its permission version, and closes the
//     pages (auth.SignOut). Both set a cookie, so both need an HTTP
//     response, and over a live page's socket are the session_cycle_live
//     error, nothing of the write applied; a sign-out of a visitor who
//     isn't signed in changes nothing.
//   - A request of a signed-in visitor loads its user once (load_user),
//     or reads it from the cache identity.user_cache keeps (auth's
//     UserCache: 0, the default, loads it once per HTTP request). A live
//     page keeps the user it mounted with: its events, infos and updates
//     ask nothing of the host, until the user's permission version moves
//     (refresh_user, a sign-out), when the next call loads it again
//     (auth's current). Every identity.live_recheck (60s) its page's
//     check loads the user afresh, and closes the page when it is gone or
//     its perms or roles changed; a page whose session ended or was
//     signed in as someone else closes at its next check (auth's
//     liveCheck). A user load_user doesn't find signs its session out.
//   - Routes' and endpoints' "auth" gates decide before the host hears of
//     the request: a page needing a sign-in sends the anonymous visitor to
//     identity.login with ?next=, a 403 without the perms; an event of a
//     gated page is refused once its user can no longer pass (auth's
//     guardEvent).
//   - A result's "login" counts a password check in the login throttle
//     web's auth uses (internal/loginthrottle): per login, per account
//     and per client address. A failure's answer is padded to
//     identity.failed_login_time; a success while the throttle holds the
//     login is refused whole with 429 and Retry-After (auth's
//     ThrottledError); login_wait asks before checking a password.

// identity is the engine's sign-in machinery, for a host declaring the
// "identity" cap.
type identity struct {
	loader      host.UserLoader
	roles       map[string][]string
	login       string
	recheck     time.Duration // negative: never
	failedLogin time.Duration // negative: no padding
	cache       *userCache    // nil: load once per request
	users       *userRecs     // versions and revocations (users.go)
	limits      loginthrottle.Limits
	throttle    loginThrottle // the process's, or the store's (throttle.go)
	calls       sync.Map      // a call's ref → *callInfo, while it runs
	app         *web.App
	tok         *bearers // bearer tokens and JWTs (tokens.go)
}

func newIdentity(cfg *host.IdentityConfig, loader host.UserLoader) (*identity, error) {
	uc, rc, fl, err := cfg.Durations()
	if err != nil {
		return nil, err
	}
	pl, pi, w, err := cfg.ThrottleLimits()
	if err != nil {
		return nil, err
	}
	lim := loginthrottle.Limits{PerLogin: pl, PerIP: pi, Window: w}
	id := &identity{loader: loader, login: cfg.LoginPath(), recheck: rc, failedLogin: fl,
		users: newUserRecs(store.NewMemory(nil)), limits: lim, throttle: loginthrottle.New(lim)}
	if cfg != nil {
		id.roles = cfg.Roles
	}
	if uc > 0 {
		id.cache = &userCache{ttl: uc, m: map[string]cachedUser{}}
	}
	return id, nil
}

// -- the user cache and versions (auth's usercache.go) -------------------

const userCacheMax = 10000

type userCache struct {
	ttl time.Duration
	mu  sync.Mutex
	m   map[string]cachedUser
	gen uint64 // bumped by every drop: a load begun before one isn't kept
}

type cachedUser struct {
	u   *host.User
	exp time.Time
}

func (c *userCache) get(uid string) (*host.User, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[uid]
	if ok && time.Now().Before(e.exp) {
		return e.u, c.gen, true
	}
	return nil, c.gen, false
}

func (c *userCache) put(uid string, u *host.User, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	now := time.Now()
	if len(c.m) >= userCacheMax {
		for k, e := range c.m {
			if !now.Before(e.exp) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= userCacheMax {
			clear(c.m)
		}
	}
	c.m[uid] = cachedUser{u: u, exp: now.Add(c.ttl)}
}

func (c *userCache) drop(uid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, uid)
	c.gen++
}

// useStore keeps the identity's users' records — and, on a shared store,
// the login throttle's counts — on st (#226).
func (id *identity) useStore(st store.Store, users *userRecs) {
	id.users = users
	if st.Shared() {
		id.throttle = storeThrottle{st: st, cfg: id.limits}
	}
}

// version is uid's permission version (users.go).
func (id *identity) version(uid string) uint64 { return id.users.version(uid) }

// refresh forgets the cached user uid and moves its permission version:
// the next request loads it, and its live pages load it again at their
// next call (auth.Refresh; the host's refresh_user) — on every engine of
// a shared store.
func (id *identity) refresh(uid string) {
	if id.cache != nil {
		id.cache.drop(uid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	if err := id.users.move(ctx, uid, false); err != nil {
		log.Printf("hostengine: moving user %s's version on the store: %v", uid, err)
	}
}

// cacheKey is a user's entry in the cache at its version: a version
// moved on another engine misses the copy loaded before.
func cacheKey(uid string, ver uint64) string { return uid + "\x00" + strconv.FormatUint(ver, 10) }

// load is user uid, from the cache when it keeps one; nil when gone.
func (id *identity) load(ctx context.Context, uid string) (*host.User, error) {
	if id.cache != nil {
		if u, _, ok := id.cache.get(cacheKey(uid, id.version(uid))); ok {
			return u, nil
		}
	}
	return id.loadFresh(ctx, uid)
}

// loadFresh asks the host (load_user), and keeps the answer when the
// cache is on.
func (id *identity) loadFresh(ctx context.Context, uid string) (*host.User, error) {
	var gen uint64
	var ck string
	if id.cache != nil {
		ck = cacheKey(uid, id.version(uid))
		_, gen, _ = id.cache.get(ck)
	}
	res, err := id.loader.LoadUser(ctx, host.LoadUserRequest{ID: uid})
	if err != nil || res.User == nil {
		if id.cache != nil {
			id.cache.drop(ck)
		}
		return nil, err
	}
	u := id.expand(uid, res)
	if id.cache != nil {
		id.cache.put(ck, u, gen)
	}
	return u, nil
}

// expand is load_user's answer as the visitor's user: its roles' perms
// added (auth's expand).
func (id *identity) expand(uid string, res host.LoadUserResult) *host.User {
	u := &host.User{ID: uid, Perms: slices.Clone(res.Perms), Roles: slices.Clone(res.Roles), Record: res.User}
	for _, r := range res.Roles {
		u.Perms = append(u.Perms, id.roles[r]...)
	}
	if u.Perms == nil {
		u.Perms = []string{}
	}
	if u.Roles == nil {
		u.Roles = []string{}
	}
	return u
}

// -- a request's identity ------------------------------------------------

// identState is a request's (a live page's: its join's) identity, kept on
// its visitorCtx.
type identState struct {
	mu      sync.Mutex
	key     string     // the session key it was resolved for
	done    bool       // resolved for key
	uid     string     // who the session is signed in as; "" for no one
	user    *host.User // the user, nil when anonymous (or gone)
	ver     uint64     // the user's permission version when loaded
	checked time.Time  // when the user was loaded (LiveRecheck)
}

// current is the user ctx's visitor is signed in as: resolved once per
// request and session (a cycle resolves it again), loaded again when its
// permission version moved (auth's current). nil for anonymous.
func (id *identity) current(ctx context.Context, vc *visitorCtx) (*host.User, error) {
	if vc.bearer != nil { // a bearer credential signed the request in (tokens.go)
		return vc.bearer.current(ctx, id), nil
	}
	key := vc.current()
	st := &vc.ident
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.done || st.key != key {
		if err := id.resolve(ctx, vc, st, key); err != nil {
			return nil, err
		}
		return st.user, nil
	}
	if st.user != nil {
		if ver := id.version(st.uid); ver != st.ver {
			// moved: signed out or revoked, maybe on another engine — the
			// session says whether it still is st.uid's
			if uid, err := vc.v.signedIn(ctx, key); err == nil && uid != st.uid {
				if err := id.resolve(ctx, vc, st, key); err != nil {
					return nil, err
				}
				return st.user, nil
			}
			u, err := id.loadFresh(context.WithoutCancel(ctx), st.uid)
			if err != nil {
				return st.user, nil // the next call tries again, as auth's current
			}
			st.user, st.ver = u, ver
		}
	}
	return st.user, nil
}

// resolve reads who key's session is signed in as and loads the user
// (auth's readSession): a user the host doesn't find signs the session
// out, its live pages closed.
func (id *identity) resolve(ctx context.Context, vc *visitorCtx, st *identState, key string) error {
	st.key, st.done, st.uid, st.user, st.ver = key, true, "", nil, 0
	if key == "" || vc.v == nil {
		return nil
	}
	uid, err := vc.v.store.userOf(ctx, key)
	if err != nil {
		st.done = false
		return err
	}
	if uid == "" {
		return nil
	}
	ver := id.version(uid)
	u, err := id.load(ctx, uid)
	if err != nil {
		st.done = false
		return err
	}
	if u == nil { // the user is gone
		if err := vc.v.store.setUser(ctx, key, ""); err != nil {
			st.done = false
			return err
		}
		id.closeKey(key)
		return nil
	}
	st.uid, st.user, st.ver, st.checked = uid, u, ver, time.Now()
	return nil
}

// signedIn sets st to uid's user u, loaded just now for a sign-in.
func (st *identState) signedIn(key, uid string, u *host.User, ver uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.key, st.done, st.uid, st.user, st.ver, st.checked = key, true, uid, u, ver, time.Now()
}

func (st *identState) signedOut(key string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.key, st.done, st.uid, st.user, st.ver = key, true, "", nil, 0
}

func (st *identState) signedInAs() string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.uid
}

// closeKey closes the live pages of the session under key.
func (id *identity) closeKey(key string) {
	if id.app == nil || key == "" {
		return
	}
	id.app.CloseLive(func(ctx context.Context) bool {
		pv := visitorOf(ctx)
		return pv != nil && pv.current() == key
	})
}

// liveCheck is a joined page's check every web.LiveCheckEvery (auth's
// liveCheck): an error closes it, and it reloads with who the visitor is
// now — once its session was signed out or in as another, and every
// LiveRecheck once its user, loaded afresh, is gone or has other perms
// or roles.
func (id *identity) liveCheck(ctx context.Context) error {
	vc := visitorOf(ctx)
	if vc == nil || vc.v == nil {
		return nil
	}
	if vc.bearer != nil {
		return id.bearerCheck(ctx, vc.bearer) // tokens.go
	}
	st := &vc.ident
	st.mu.Lock()
	uid, cur, checked, done := st.uid, st.user, st.checked, st.done
	st.mu.Unlock()
	if !done || uid == "" {
		return nil
	}
	now, err := vc.v.store.userOf(ctx, vc.current())
	if err != nil {
		log.Printf("hostengine: reading a live page's session from the store: %v", err)
		return nil // the next check reads it again: a store's blip doesn't reload every page
	}
	if now != uid {
		return errors.New("hostengine: the sign-in ended")
	}
	if id.recheck < 0 || time.Since(checked) < id.recheck {
		return nil
	}
	fresh, err := id.loadFresh(ctx, uid)
	if err != nil {
		log.Printf("hostengine: loading user %s again for a live page: %v", uid, err)
		return nil // the next check tries again: a host's database down doesn't reload every page
	}
	if fresh == nil || cur == nil {
		return errors.New("hostengine: the user is gone")
	}
	if !sameSet(fresh.Perms, cur.Perms) || !sameSet(fresh.Roles, cur.Roles) {
		return errors.New("hostengine: the user's perms changed")
	}
	st.mu.Lock()
	st.checked = time.Now()
	st.mu.Unlock()
	return nil
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// -- calls: their ref for login_wait, their start for padding -------------

type callInfo struct {
	ref   string
	vc    *visitorCtx
	start time.Time
}

type callKey struct{}

// begin marks ctx as a call the host may name in login_wait while it
// runs; done ends that.
func (id *identity) begin(ctx context.Context) (context.Context, func()) {
	vc := visitorOf(ctx)
	if vc == nil {
		return ctx, func() {}
	}
	b := make([]byte, 16)
	rand.Read(b)
	ci := &callInfo{ref: hex.EncodeToString(b), vc: vc, start: time.Now()}
	id.calls.Store(ci.ref, ci)
	return context.WithValue(ctx, callKey{}, ci), func() { id.calls.Delete(ci.ref) }
}

func callOf(ctx context.Context) *callInfo {
	ci, _ := ctx.Value(callKey{}).(*callInfo)
	return ci
}

// loginWait answers the host's login_wait: how long attempts for a login
// (and the account it found) from the call's client must wait.
func (id *identity) loginWait(req host.LoginWaitRequest) (host.LoginWaitResult, error) {
	v, ok := id.calls.Load(req.Call)
	if !ok {
		return host.LoginWaitResult{}, &host.Error{Code: "not_in_call", Message: "login_wait names a call that isn't running: the visitor's \"call\" of the request, event or mount being served"}
	}
	d := id.wait(v.(*callInfo).vc, req.Login, req.User)
	return waitResult(d), nil
}

func (id *identity) wait(vc *visitorCtx, login, uid string) time.Duration {
	now := time.Now()
	d := id.throttle.Wait(login, clientIP(vc), now)
	if uid != "" {
		d = max(d, id.throttle.WaitUser(uid, now))
	}
	return d
}

func clientIP(vc *visitorCtx) string {
	if vc == nil || vc.r == nil {
		return ""
	}
	return web.ClientIP(vc.r)
}

// throttleMessage is auth's ThrottledError's.
func throttleMessage(d time.Duration) string {
	m := int(math.Ceil(d.Minutes()))
	if m <= 1 {
		return "too many failed logins; try again in a minute"
	}
	return fmt.Sprintf("too many failed logins; try again in %d minutes", m)
}

// retryAfter is the Retry-After auth answers a throttled login with.
func retryAfter(d time.Duration) int { return int(d.Seconds()) + 1 }

func waitResult(d time.Duration) host.LoginWaitResult {
	if d <= 0 {
		return host.LoginWaitResult{}
	}
	return host.LoginWaitResult{RetryAfter: retryAfter(d), Message: throttleMessage(d)}
}

// attempt counts a result's login outcome (auth's Verify): a failure
// counted and its answer padded, a success refused while the throttle
// holds its login or account — a 429 with Retry-After, nothing of the
// result applied — else its failures forgotten.
func (id *identity) attempt(ctx context.Context, vc *visitorCtx, a *host.LoginAttempt) error {
	ip, now := clientIP(vc), time.Now()
	if !a.OK {
		id.throttle.Fail(a.Login, ip, a.User, now)
		if ci := callOf(ctx); ci != nil && id.failedLogin > 0 {
			if d := id.failedLogin - time.Since(ci.start); d > 0 {
				t := time.NewTimer(d)
				defer t.Stop()
				select {
				case <-t.C:
				case <-ctx.Done():
				}
			}
		}
		return nil
	}
	if d := id.wait(vc, a.Login, a.User); d > 0 {
		vc.mu.Lock()
		if vc.w != nil && !vc.live {
			vc.w.Header().Set("Retry-After", strconv.Itoa(retryAfter(d)))
		}
		vc.mu.Unlock()
		return &web.Error{Status: http.StatusTooManyRequests, Message: throttleMessage(d)}
	}
	id.throttle.Succeed(a.Login, a.User)
	return nil
}

// -- gates -----------------------------------------------------------------

// gate decides g for ctx's visitor: nil, web.Unauthorized or web.Forbidden.
func gate(ctx context.Context, g *host.Gate) error {
	if g == nil {
		return nil
	}
	vc := visitorOf(ctx)
	if vc == nil || vc.v == nil || vc.v.ident == nil {
		return errors.New("hostengine: a gated route, and no identity: the host declares the \"identity\" cap")
	}
	u, err := vc.v.ident.current(ctx, vc)
	if err != nil {
		return err
	}
	switch g.Allow(u) {
	case nil:
		web.NoteRequest(ctx, web.RequestNote{Section: "Auth", Name: "Gate", Value: g.String() + ": allowed"})
		return nil
	case host.ErrUnauthenticated:
		web.NoteRequest(ctx, web.RequestNote{Section: "Auth", Name: "Gate", Value: g.String() + ": refused, unauthorized", Refused: true})
		return web.Unauthorized
	}
	web.NoteRequest(ctx, web.RequestNote{Section: "Auth", Name: "Gate", Value: g.String() + ": refused, forbidden", Refused: true})
	return web.Forbidden
}

// gatePage decides a page's gate (its route's "auth"): an anonymous
// visitor goes to the login page, asked to come back (auth's wrapRoute).
func gatePage(ctx context.Context, g *host.Gate) error {
	err := gate(ctx, g)
	if err != web.Unauthorized {
		return err
	}
	next := ""
	if u := ui.PageURL(ctx); u != nil {
		next = u.RequestURI()
	}
	return web.Redirect(visitorOf(ctx).v.ident.loginURL(next))
}

// gateEndpoint decides an endpoint's gate, answering w itself when it
// refuses: an anonymous browser's GET goes to the login page (302, with
// next), its other methods there too (303); anything else gets the error.
func gateEndpoint(w http.ResponseWriter, r *http.Request, g *host.Gate) (refused bool, err error) {
	err = gate(r.Context(), g)
	if err == nil {
		return false, nil
	}
	if err == web.Unauthorized && web.AcceptsHTML(r) {
		id := visitorOf(r.Context()).v.ident
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			http.Redirect(w, r, id.loginURL(r.URL.RequestURI()), http.StatusFound)
		} else {
			http.Redirect(w, r, id.loginURL(""), http.StatusSeeOther)
		}
		return true, nil
	}
	if err == web.Unauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer") // auth's wrapRoute
	}
	return true, err
}

// gateEvent refuses an event of a gated page whose visitor can't pass
// its gate any more (auth's guardEvent: a page's events check the
// identity it joined with, as current).
func (b visitorBridge) gateEvent(ctx context.Context) error {
	if b.v.ident == nil || b.v.routeGate == nil {
		return nil
	}
	u := ui.PageURL(ctx)
	if u == nil {
		return nil
	}
	return gate(ctx, b.v.routeGate(u.Path))
}

// loginURL is the login page, asked to come back to next (auth's).
func (id *identity) loginURL(next string) string {
	if next == "" || !safeNext(next) {
		return id.login
	}
	sep := "?"
	if strings.Contains(id.login, "?") {
		sep = "&"
	}
	return id.login + sep + "next=" + url.QueryEscape(next)
}

// safeNext is auth.SafeNext: a path of this site, never another site.
func safeNext(next string) bool {
	if next == "" || len(next) > 2048 || next[0] != '/' {
		return false
	}
	for i := 0; i < len(next); i++ {
		if c := next[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	if len(next) > 1 && next[1] == '/' {
		return false
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	if strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\x00") {
		return false
	}
	for i := 0; i < len(u.Path); i++ {
		if c := u.Path[i]; c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// -- applying a result's identity writes --------------------------------------

var errSignInOut = &host.Error{Code: "bad_result", Message: "a session write both signs in and out"}

// begin marks a call for login_wait and failed-login padding (identity's
// begin); nothing without identity.
func (v *visitors) begin(ctx context.Context) (context.Context, func()) {
	if v.ident == nil {
		return ctx, func() {}
	}
	return v.ident.begin(ctx)
}

// checkWrite refuses a write whose identity parts contradict each other.
func (id *identity) checkWrite(w *host.SessionWrite) error {
	if w.SignIn != nil && w.SignOut {
		return errSignInOut
	}
	if w.SignIn != nil && w.SignIn.User == "" {
		return &host.Error{Code: "bad_result", Message: "sign_in names no user"}
	}
	if w.Login != nil && !w.Login.OK && w.SignIn != nil {
		return &host.Error{Code: "bad_result", Message: "a failed login (login.ok false) signs nobody in"}
	}
	return nil
}

var errNoIdentity = &host.Error{Code: "bad_result", Message: "sign_in, sign_out and login are the identity capability's: the host lists \"identity\" in ready's caps"}

// writeIdentity applies a session write signing in or out, or reporting
// a login (auth's Login, SignIn and SignOut): the login outcome first, a
// throttled success applying nothing; then a sign-out — the session
// ended, a new one begun with the write's values — or the values and a
// sign-in, which loads the user afresh and rotates the session as a
// cycle does. A rotation needs an HTTP response, as a cycle does.
func (v *visitors) writeIdentity(ctx context.Context, w *host.SessionWrite) error {
	id := v.ident
	if id == nil {
		return errNoIdentity
	}
	if err := id.checkWrite(w); err != nil {
		return err
	}
	vc := visitorOf(ctx)
	if vc == nil {
		return errNoVisitor
	}
	vc.mu.Lock()
	live, key := vc.live || vc.w == nil, vc.key
	vc.mu.Unlock()
	signedIn := ""
	if key != "" {
		var err error
		if signedIn, err = v.store.userOf(ctx, key); err != nil {
			return err
		}
	}
	signOut := w.SignOut && signedIn != ""
	if (w.Cycle || w.SignIn != nil || signOut) && live {
		return errCycleLive
	}
	if key == "" && w.Login != nil && w.SignIn == nil && !w.SignOut && !w.Cycle && len(w.Set) == 0 && len(w.Delete) == 0 {
		return id.attempt(ctx, vc, w.Login) // a token-only request's login (api.go): no session, the throttle counts it
	}
	if key == "" {
		return errNoVisitor
	}
	if w.Login != nil {
		if err := id.attempt(ctx, vc, w.Login); err != nil {
			return err
		}
	}
	var u *host.User
	var ver uint64
	if w.SignIn != nil {
		ver = id.version(w.SignIn.User)
		var err error
		if u, err = id.loadFresh(ctx, w.SignIn.User); err != nil {
			return err
		}
		if u == nil {
			return &host.Error{Code: "no_user", Message: "sign_in: load_user finds no user " + w.SignIn.User}
		}
	}
	vc.mu.Lock()
	old := vc.key
	rotated, err := false, error(nil)
	switch {
	case signOut:
		id.refresh(signedIn)
		if err = v.store.end(ctx, old); err != nil {
			break
		}
		vc.key, rotated = v.mint(vc), true
		vc.ident.signedOut(vc.key)
		err = v.store.apply(ctx, vc.key, w.Set, w.Delete, VisitorTTL)
	default:
		if err = v.store.apply(ctx, old, w.Set, w.Delete, VisitorTTL); err != nil {
			break
		}
		if w.Cycle || w.SignIn != nil {
			vc.key, rotated = v.mint(vc), true
			if err = v.store.move(ctx, old, vc.key, VisitorTTL); err != nil {
				break
			}
		}
		if w.SignIn != nil {
			if err = v.store.setUser(ctx, vc.key, w.SignIn.User); err != nil {
				break
			}
			vc.ident.signedIn(vc.key, w.SignIn.User, u, ver)
		}
	}
	vc.mu.Unlock()
	if rotated {
		id.closeKey(old)
	}
	return err
}

// checkIdentityCap fails ready for a manifest using identity from a host
// without the cap, and for the cap without the session cap it needs.
func checkIdentityCap(m *host.Manifest, caps hostproto.Caps) error {
	if caps.Identity && !caps.Session {
		return fmt.Errorf("the host declared the %q cap without %q: a sign-in lives in the visitor's session", hostproto.CapIdentity, hostproto.CapSession)
	}
	if caps.Identity {
		return nil
	}
	if m.Identity != nil {
		return fmt.Errorf("the manifest declares identity, and the host didn't declare the %q cap: a host answering load_user lists it in ready's caps", hostproto.CapIdentity)
	}
	if at, ok := m.Gated(); ok {
		return fmt.Errorf("the manifest's %s has an auth gate, and the host didn't declare the %q cap: a host answering load_user lists it in ready's caps", at, hostproto.CapIdentity)
	}
	return nil
}

// identityCall answers the host's refresh_user and login_wait.
func (e *engine) identityCall(method string, params json.RawMessage) (any, error) {
	id := e.ident.Load()
	if id == nil {
		if e.app.Load() == nil {
			return nil, &host.Error{Code: "not_ready", Message: method + " before ready was answered"}
		}
		return nil, &host.Error{Code: "no_identity", Message: method + ": the host didn't declare the \"identity\" cap"}
	}
	switch method {
	case "refresh_user":
		var p host.RefreshUserRequest
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if p.ID == "" {
			return nil, &host.Error{Code: "bad_params", Message: "refresh_user: no id"}
		}
		id.refresh(p.ID)
		return nil, nil
	}
	var p host.LoginWaitRequest
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	return id.loginWait(p)
}
