package hostengine

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/jwtverify"
)

// Bearer credentials (#188): under the "identity" cap a request's
// Authorization: Bearer signs it in, as a Go app's auth module reads it
// (auth's authenticate, verifyBearer, verifyJWT) — whatever the route, a
// token-only prefix's or not:
//
//   - An opaque token the engine issued (issue_token, auth's Issue):
//     "vka_" and 32 random bytes, base64url. The engine keeps its
//     SHA-256, never the token, with its user, name and expiry
//     (identity.token_ttl, 30 days by default, or the call's ttl), in its
//     memory as auth's MemoryTokens keeps them: lost when the engine
//     exits — every client needs a new one after a restart — and not
//     shared between engines. revoke_token deletes one; revoke_user
//     every one of a user, with its sessions.
//   - A JWT another service issued, verified with the app's [jwt] table
//     (internal/jwtverify, the rules auth.JWT applies): HS256 with key or
//     RS256 with public_key, issuer, audience, leeway. Its "sub" is the
//     user id load_user takes. A JWT keeps no state: it survives a
//     restart, and revoke_user refuses the user's JWTs issued before it
//     (by "iat"; one without iat, every one) — in this engine.
//
// The user is loaded as a session's is (load_user, the user cache). A
// credential that doesn't verify — malformed, unknown, expired, revoked,
// a JWT without [jwt], of another algorithm, a user load_user doesn't find
// — is a 401 "invalid or expired token" before any route runs: a client
// that sent one wants to know, rather than be served as anonymous. As in
// Go, verification failures aren't throttled: the login throttle counts
// password checks (a token endpoint's "login" report).

// bearerTokenTTL caps what issue_token's ttl may ask: ten years.
const bearerTokenTTL = 10 * 365 * 24 * time.Hour

var errBadToken = &web.Error{Status: http.StatusUnauthorized, Message: "invalid or expired token"}

// bearers is the identity's bearer machinery.
type bearers struct {
	store  *tokenStore
	ttl    time.Duration
	jwt    *jwtverify.Config // nil: JWTs refused
	visits *visits           // the sessions revoke_user ends

	mu     sync.Mutex
	epochs map[string]time.Time // uid → revoked at (auth's epochs)
}

// bearerState is a request's bearer sign-in, kept on its visitorCtx.
type bearerState struct {
	via      string    // viaToken or viaJWT
	key      string    // an opaque token's store key
	exp, iat time.Time // a JWT's

	mu      sync.Mutex
	uid     string
	user    *host.User
	ver     uint64
	checked time.Time
}

const (
	viaToken = "bearer token"
	viaJWT   = "JWT"
)

// withTokens readies the identity's bearer tokens: their default ttl
// (identity.token_ttl) and the [jwt] table, when the manifest declares it
// and a layer sets its key or public_key.
func (v *visitors) withTokens(m *host.Manifest, cfg map[string]any) error {
	if v.ident == nil {
		return nil
	}
	ttl, err := m.Identity.TokenTTLDuration()
	if err != nil {
		return err
	}
	b := &bearers{store: newTokenStore(), ttl: ttl, visits: v.store, epochs: map[string]time.Time{}}
	if m.JWTDeclared() {
		if b.jwt, err = jwtConfig(cfg); err != nil {
			return err
		}
	}
	v.ident.tok = b
	return nil
}

// jwtConfig is the resolved [jwt] table as a verifier; nil when neither
// key nor public_key is set.
func jwtConfig(cfg map[string]any) (*jwtverify.Config, error) {
	sec, _ := cfg[host.JWTSection].(map[string]any)
	str := func(k string) string { s, _ := sec[k].(string); return s }
	c := &jwtverify.Config{Issuer: str("issuer"), Audience: str("audience")}
	if f, ok := sec["leeway"].(float64); ok { // a duration's seconds (config.go)
		c.Leeway = time.Duration(f * float64(time.Second))
	}
	if k := str("key"); k != "" {
		c.Key = []byte(k)
	}
	if pk := str("public_key"); pk != "" {
		key, err := rsaPublicKey(pk)
		if err != nil {
			return nil, fmt.Errorf("[%s] public_key: %v", host.JWTSection, err)
		}
		c.PublicKey = key
	}
	if c.Key == nil && c.PublicKey == nil {
		return nil, nil
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("[%s]: %v", host.JWTSection, strings.NewReplacer("JWT.Key", "key", "Key (HS256)", "key (HS256)", "PublicKey (RS256)", "public_key (RS256)").Replace(err.Error()))
	}
	return c, nil
}

// rsaPublicKey reads an RSA public key: a PEM block (PKIX or PKCS #1), or
// the path of a file holding one.
func rsaPublicKey(s string) (*rsa.PublicKey, error) {
	data := []byte(s)
	if !strings.Contains(s, "-----BEGIN") {
		b, err := os.ReadFile(s)
		if err != nil {
			return nil, fmt.Errorf("neither a PEM block nor a readable file: %v", err)
		}
		data = b
	}
	blk, _ := pem.Decode(data)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS1PublicKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("not a public key: %v", err)
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("not an RSA key (RS256 is the one algorithm with a public key)")
	}
	return rk, nil
}

// -- the token store (auth's MemoryTokens) ---------------------------------

type tokenStore struct {
	mu    sync.Mutex
	m     map[string]tokenEntry
	saves int
}

type tokenEntry struct {
	user, name       string
	created, expires time.Time
}

func newTokenStore() *tokenStore { return &tokenStore{m: map[string]tokenEntry{}} }

func (s *tokenStore) get(key string) (tokenEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[key]
	return t, ok
}

func (s *tokenStore) save(key string, t tokenEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = t
	if s.saves++; s.saves%1000 == 0 {
		now := time.Now()
		for k, v := range s.m {
			if now.After(v.expires) {
				delete(s.m, k)
			}
		}
	}
}

func (s *tokenStore) delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
}

func (s *tokenStore) deleteUser(uid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		if v.user == uid {
			delete(s.m, k)
		}
	}
}

func (b *bearers) revoked(uid string, iat time.Time) bool {
	b.mu.Lock()
	at, ok := b.epochs[uid]
	b.mu.Unlock()
	return ok && (iat.IsZero() || !iat.After(at))
}

// wellFormedToken reports whether tok could be an issued token.
func wellFormedToken(tok string) bool {
	s, ok := strings.CutPrefix(tok, host.TokenPrefix)
	return ok && wellFormed(s)
}

// -- a request's bearer credential -------------------------------------------

// authenticate reads r's Authorization: Bearer into vc (auth's
// authenticate): nothing without one; errBadToken when it doesn't verify.
func (id *identity) authenticate(ctx context.Context, vc *visitorCtx, r *http.Request) error {
	h := r.Header.Get("Authorization")
	if len(h) <= 7 || !strings.EqualFold(h[:7], "bearer ") || id.tok == nil {
		return nil
	}
	tok := strings.TrimSpace(h[7:])
	b := &bearerState{}
	var err error
	if jwtverify.IsJWT(tok) {
		err = id.verifyJWT(ctx, b, tok)
	} else {
		err = id.verifyToken(ctx, b, tok)
	}
	if err != nil {
		return err
	}
	b.checked = time.Now()
	vc.bearer = b
	web.NoteRequest(ctx, web.RequestNote{Section: "Auth", Name: "Identity", Value: b.uid + " (" + b.via + ")"})
	return nil
}

func (id *identity) verifyToken(ctx context.Context, b *bearerState, tok string) error {
	if !wellFormedToken(tok) {
		return errBadToken
	}
	key := storeKey(tok)
	t, ok := id.tok.store.get(key)
	if !ok || time.Now().After(t.expires) {
		if ok {
			id.closeBearer(func(s *bearerState) bool { return s.key == key })
		}
		return errBadToken
	}
	return id.bearerUser(ctx, b, viaToken, key, t.user)
}

func (id *identity) verifyJWT(ctx context.Context, b *bearerState, tok string) error {
	if id.tok.jwt == nil {
		return errBadToken
	}
	c, err := id.tok.jwt.Verify(tok, time.Now())
	if err != nil {
		return errBadToken
	}
	b.exp, b.iat = c.Expires(), c.Issued()
	if id.tok.revoked(c.Sub, b.iat) {
		return errBadToken
	}
	return id.bearerUser(ctx, b, viaJWT, "", c.Sub)
}

// bearerUser loads the credential's user into b: errBadToken when the
// host doesn't find it.
func (id *identity) bearerUser(ctx context.Context, b *bearerState, via, key, uid string) error {
	ver := id.version(uid)
	u, err := id.load(ctx, uid)
	if err != nil {
		return err
	}
	if u == nil {
		return errBadToken
	}
	b.via, b.key, b.uid, b.user, b.ver = via, key, uid, u, ver
	return nil
}

// current is b's user, loaded again once its permission version moved
// (refresh_user, revoke_user), as a session's is.
func (b *bearerState) current(ctx context.Context, id *identity) *host.User {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ver := id.version(b.uid); ver != b.ver {
		if u, err := id.loadFresh(context.WithoutCancel(ctx), b.uid); err == nil {
			b.user, b.ver = u, ver
		}
	}
	return b.user
}

// stillValid reports whether b's credential still signs in (auth's
// stillValid): the token kept and not expired, the JWT not expired nor
// revoked.
func (id *identity) stillValid(b *bearerState) bool {
	now := time.Now()
	if b.via == viaJWT {
		return now.Before(b.exp) && !id.tok.revoked(b.uid, b.iat)
	}
	t, ok := id.tok.store.get(b.key)
	return ok && t.user == b.uid && now.Before(t.expires)
}

// bearerCheck is a live page's check (liveCheck) when a bearer credential
// signed it in: closed once the credential ends, and every live_recheck
// once its user, loaded afresh, is gone or has other perms or roles.
func (id *identity) bearerCheck(ctx context.Context, b *bearerState) error {
	if !id.stillValid(b) {
		return errors.New("hostengine: the bearer credential ended")
	}
	b.mu.Lock()
	uid, cur, checked := b.uid, b.user, b.checked
	b.mu.Unlock()
	if id.recheck < 0 || time.Since(checked) < id.recheck {
		return nil
	}
	fresh, err := id.loadFresh(ctx, uid)
	if err != nil {
		log.Printf("hostengine: loading user %s again for a live page: %v", uid, err)
		return nil
	}
	if fresh == nil || cur == nil {
		return errors.New("hostengine: the user is gone")
	}
	if !sameSet(fresh.Perms, cur.Perms) || !sameSet(fresh.Roles, cur.Roles) {
		return errors.New("hostengine: the user's perms changed")
	}
	b.mu.Lock()
	b.checked = time.Now()
	b.mu.Unlock()
	return nil
}

// closeBearer closes the live pages a bearer credential match reports
// true for signed in.
func (id *identity) closeBearer(match func(*bearerState) bool) {
	if id.app == nil {
		return
	}
	id.app.CloseLive(func(ctx context.Context) bool {
		vc := visitorOf(ctx)
		return vc != nil && vc.bearer != nil && match(vc.bearer)
	})
}

// refuseBearer answers a request whose bearer credential doesn't verify,
// as auth's middleware does: the error page or JSON the request takes.
// An error other than the credential's own (load_user failing) is logged,
// never the token.
func (v *visitors) refuseBearer(w http.ResponseWriter, r *http.Request, err error) {
	if err != errBadToken {
		log.Printf("hostengine: %s %s: loading a bearer credential's user: %v", r.Method, r.URL.Path, err)
	}
	v.app.WriteError(w, r, err, web.AcceptsHTML(r))
}

// -- the host's calls ---------------------------------------------------------

// tokenCall answers the host's issue_token, revoke_token and revoke_user.
func (e *engine) tokenCall(method string, params json.RawMessage) (any, error) {
	id := e.ident.Load()
	if id == nil || id.tok == nil {
		if e.app.Load() == nil {
			return nil, &host.Error{Code: "not_ready", Message: method + " before ready was answered"}
		}
		return nil, &host.Error{Code: "no_identity", Message: method + ": the host didn't declare the \"identity\" cap"}
	}
	switch method {
	case "issue_token":
		var p host.IssueTokenRequest
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		return id.issue(p)
	case "revoke_token":
		var p host.RevokeTokenRequest
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if !wellFormedToken(p.Token) {
			return nil, &host.Error{Code: "bad_params", Message: "revoke_token: not a token the engine issues (\"" + host.TokenPrefix + "…\")"}
		}
		key := storeKey(p.Token)
		id.tok.store.delete(key)
		id.closeBearer(func(s *bearerState) bool { return s.key == key })
		return nil, nil
	}
	var p host.RevokeUserRequest
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.ID == "" {
		return nil, &host.Error{Code: "bad_params", Message: "revoke_user: no id"}
	}
	id.revokeUser(p.ID)
	return nil, nil
}

// issue makes a bearer token for p.User (auth's Issue): returned once,
// its SHA-256 kept.
func (id *identity) issue(p host.IssueTokenRequest) (host.IssueTokenResult, error) {
	if p.User == "" {
		return host.IssueTokenResult{}, &host.Error{Code: "bad_params", Message: "issue_token: no user"}
	}
	ttl := id.tok.ttl
	if p.TTL != "" {
		d, err := time.ParseDuration(p.TTL)
		if err != nil || d <= 0 || d > bearerTokenTTL {
			return host.IssueTokenResult{}, &host.Error{Code: "bad_params", Message: fmt.Sprintf("issue_token: ttl %q isn't a positive duration of at most ten years (\"720h\")", p.TTL)}
		}
		ttl = d
	}
	tok, now := host.TokenPrefix+newSecret(), time.Now()
	exp := now.Add(ttl)
	id.tok.store.save(storeKey(tok), tokenEntry{user: p.User, name: p.Name, created: now, expires: exp})
	return host.IssueTokenResult{Token: tok, Expires: exp.UTC().Format(time.RFC3339), ExpiresIn: int64(ttl / time.Second)}, nil
}

// revokeUser ends every sign-in of uid (auth's RevokeUser): its tokens
// deleted, its JWTs issued before now refused, its cached copy dropped,
// the sessions signed in as it ended, and its live pages closed.
func (id *identity) revokeUser(uid string) {
	id.tok.mu.Lock()
	id.tok.epochs[uid] = time.Now()
	id.tok.mu.Unlock()
	id.refresh(uid)
	id.tok.store.deleteUser(uid)
	ended := id.tok.visits.endUser(uid)
	if id.app == nil {
		return
	}
	id.app.CloseLive(func(ctx context.Context) bool {
		vc := visitorOf(ctx)
		if vc == nil {
			return false
		}
		if vc.bearer != nil {
			return vc.bearer.uid == uid
		}
		return ended[vc.current()]
	})
}

// endUser ends the sessions signed in as uid, returning their keys.
func (s *visits) endUser(uid string) map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for k, v := range s.m {
		if v.user == uid {
			delete(s.m, k)
			out[k] = true
		}
	}
	return out
}
