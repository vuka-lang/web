package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"sync"
	"time"

	"github.com/vuka-lang/web/v2/internal/jwtverify"
)

// JWT verifies bearer JSON Web Tokens another service issued (an identity
// provider, a gateway): HS256 with a shared Key, or RS256 with PublicKey —
// one of them, which also pins the algorithm a token must name. The token's
// subject (the "sub" claim) is the user id Users.Load takes; its "exp" is
// required. auth never issues JWTs: its own tokens are opaque (Issue).
type JWT struct {
	Key       []byte         // HS256's secret, at least 32 bytes
	PublicKey *rsa.PublicKey // RS256's key
	Issuer    string         // the "iss" a token must carry, when set
	Audience  string         // an "aud" a token must list, when set
	Leeway    time.Duration  // clock skew allowed on exp and nbf; a minute when 0
}

func (j *JWT) validate() error {
	if err := j.config().Validate(); err != nil {
		return errors.New("auth: " + err.Error())
	}
	return nil
}

// config is j as internal/jwtverify verifies with it: the rules the host
// engine's JWTs follow too.
func (j *JWT) config() *jwtverify.Config {
	return &jwtverify.Config{Key: j.Key, PublicKey: j.PublicKey, Issuer: j.Issuer, Audience: j.Audience, Leeway: j.Leeway}
}

// isJWT tells a JWT (three dot-separated parts) from an opaque token.
func isJWT(tok string) bool { return jwtverify.IsJWT(tok) }

// verifyJWT signs the request in with a JWT; one that doesn't verify is an
// error.
func (a *Auth) verifyJWT(ctx context.Context, st *state, tok string) error {
	j := a.cfg.JWT
	if j == nil {
		return errBadCredentials
	}
	c, err := j.verify(tok, time.Now())
	if err != nil {
		return errBadCredentials
	}
	iat := c.Issued()
	if a.jwtEpoch.revoked(c.Sub, iat) {
		return errBadCredentials
	}
	id, err := a.load(ctx, c.Sub)
	if err != nil {
		return err
	}
	if id == nil {
		return errBadCredentials
	}
	st.id, st.via, st.exp, st.iat = id, viaJWT, c.Expires(), iat
	return nil
}

func (j *JWT) verify(tok string, now time.Time) (*jwtverify.Claims, error) {
	return j.config().Verify(tok, now)
}

// epochs are the times users were revoked, for tokens auth can't delete:
// JWTs issued before are refused. Per process.
type epochs struct {
	mu sync.Mutex
	m  map[string]time.Time
}

func (e *epochs) revoke(uid string, at time.Time) {
	e.mu.Lock()
	e.m[uid] = at
	e.mu.Unlock()
}

// revoked reports whether a token of uid issued at iat (zero: unknown) was
// revoked since.
func (e *epochs) revoked(uid string, iat time.Time) bool {
	e.mu.Lock()
	at, ok := e.m[uid]
	e.mu.Unlock()
	return ok && (iat.IsZero() || !iat.After(at))
}
