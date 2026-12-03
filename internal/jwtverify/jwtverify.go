// Package jwtverify verifies JSON Web Tokens another service issued: the
// one implementation of the rules web's auth module (auth.JWT) and the
// host engine (internal/hostengine, a host app's [jwt]) both apply.
//
// HS256 with a shared Key, or RS256 with PublicKey — one of them, which
// also pins the algorithm a token must name ("none", another algorithm and
// the other key's are refused). The subject ("sub") and expiry ("exp") are
// required; "nbf" is honoured; Issuer and Audience, when set, must match;
// a token naming a critical header ("crit") is refused.
package jwtverify

import (
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Prefix starts the opaque tokens web issues, which are never JWTs.
const Prefix = "vka_"

// Config is what a token is verified against.
type Config struct {
	Key       []byte         // HS256's secret, at least 32 bytes
	PublicKey *rsa.PublicKey // RS256's key
	Issuer    string         // the "iss" a token must carry, when set
	Audience  string         // an "aud" a token must list, when set
	Leeway    time.Duration  // clock skew allowed on exp and nbf; a minute when 0
}

// Validate reports a Config that can't verify anything: neither key, or
// both, or an HS256 secret shorter than 32 bytes.
func (c *Config) Validate() error {
	switch {
	case (c.Key == nil) == (c.PublicKey == nil):
		return errors.New("JWT needs Key (HS256) or PublicKey (RS256), one of them")
	case c.Key != nil && len(c.Key) < 32:
		return errors.New("JWT.Key is shorter than 32 bytes")
	}
	return nil
}

// IsJWT tells a JWT (three dot-separated parts) from an opaque token.
func IsJWT(tok string) bool {
	return strings.Count(tok, ".") == 2 && !strings.HasPrefix(tok, Prefix)
}

// Claims are the claims a verified token carries that the verifiers read.
type Claims struct {
	Sub string          `json:"sub"`
	Iss string          `json:"iss"`
	Aud json.RawMessage `json:"aud"`
	Exp *float64        `json:"exp"`
	Nbf *float64        `json:"nbf"`
	Iat *float64        `json:"iat"`
}

// Expires is the token's exp.
func (c *Claims) Expires() time.Time { return UnixTime(*c.Exp) }

// Issued is the token's iat; zero when it has none.
func (c *Claims) Issued() time.Time {
	if c.Iat == nil {
		return time.Time{}
	}
	return UnixTime(*c.Iat)
}

// UnixTime is a NumericDate as a time.
func UnixTime(f float64) time.Time { return time.Unix(int64(f), 0) }

// ErrInvalid is every refusal: what was wrong is never told.
var ErrInvalid = errors.New("invalid JWT")

// Verify checks tok against c at now: its claims, or ErrInvalid.
func (c *Config) Verify(tok string, now time.Time) (*Claims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || len(tok) > 8192 {
		return nil, ErrInvalid
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	pb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, ErrInvalid
	}
	var h struct {
		Alg  string   `json:"alg"`
		Crit []string `json:"crit"`
	}
	if json.Unmarshal(hb, &h) != nil || len(h.Crit) > 0 {
		return nil, ErrInvalid
	}
	signed := []byte(parts[0] + "." + parts[1])
	switch {
	case c.Key != nil && h.Alg == "HS256":
		mac := hmac.New(sha256.New, c.Key)
		mac.Write(signed)
		if !hmac.Equal(sig, mac.Sum(nil)) {
			return nil, ErrInvalid
		}
	case c.PublicKey != nil && h.Alg == "RS256":
		sum := sha256.Sum256(signed)
		if rsa.VerifyPKCS1v15(c.PublicKey, crypto.SHA256, sum[:], sig) != nil {
			return nil, ErrInvalid
		}
	default: // "none", another algorithm, or the other key's
		return nil, ErrInvalid
	}
	var cl Claims
	if json.Unmarshal(pb, &cl) != nil || cl.Sub == "" || cl.Exp == nil {
		return nil, ErrInvalid
	}
	leeway := c.Leeway
	if leeway == 0 {
		leeway = time.Minute
	}
	if now.After(UnixTime(*cl.Exp).Add(leeway)) {
		return nil, ErrInvalid
	}
	if cl.Nbf != nil && now.Add(leeway).Before(UnixTime(*cl.Nbf)) {
		return nil, ErrInvalid
	}
	if c.Issuer != "" && cl.Iss != c.Issuer {
		return nil, ErrInvalid
	}
	if c.Audience != "" && !audience(cl.Aud, c.Audience) {
		return nil, ErrInvalid
	}
	return &cl, nil
}

// audience reports whether the aud claim (a string or a list) names want.
func audience(raw json.RawMessage, want string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == want
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		for _, a := range many {
			if a == want {
				return true
			}
		}
	}
	return false
}
