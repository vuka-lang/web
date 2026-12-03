package jwtverify

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"testing"
	"time"
)

func enc(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }

func hs(key []byte, header, claims map[string]any) string {
	s := enc(header) + "." + enc(claims)
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return s + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func rs(k *rsa.PrivateKey, claims map[string]any) string {
	s := enc(map[string]any{"alg": "RS256"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(s))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	return s + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// The rules, both algorithms: the key pins the algorithm — an RS256
// config refuses an HS256 token signed with its public key's bytes (the
// algorithm confusion), and an HS256 config refuses RS256 and none.
func TestVerify(t *testing.T) {
	now := time.Now()
	exp := float64(now.Add(time.Hour).Unix())
	cl := map[string]any{"sub": "7", "exp": exp, "iss": "idp", "aud": "shop"}

	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	rsCfg := &Config{PublicKey: &k.PublicKey, Issuer: "idp", Audience: "shop"}
	if c, err := rsCfg.Verify(rs(k, cl), now); err != nil || c.Sub != "7" {
		t.Fatalf("RS256: %v", err)
	}
	if _, err := rsCfg.Verify(hs(pubPEM, map[string]any{"alg": "HS256"}, cl), now); err == nil {
		t.Fatal("an HS256 token signed with the RS256 public key passed")
	}
	if _, err := rsCfg.Verify(hs(der, map[string]any{"alg": "HS256"}, cl), now); err == nil {
		t.Fatal("an HS256 token signed with the public key's DER passed")
	}

	key := []byte("0123456789abcdef0123456789abcdef")
	hsCfg := &Config{Key: key, Leeway: time.Second}
	if _, err := hsCfg.Verify(hs(key, map[string]any{"alg": "HS256"}, cl), now); err != nil {
		t.Fatalf("HS256: %v", err)
	}
	for name, tok := range map[string]string{
		"RS256 under a key": rs(k, cl),
		"none":              enc(map[string]any{"alg": "none"}) + "." + enc(cl) + ".",
		"crit":              hs(key, map[string]any{"alg": "HS256", "crit": []string{"x"}}, cl),
		"expired":           hs(key, map[string]any{"alg": "HS256"}, map[string]any{"sub": "7", "exp": float64(now.Add(-2 * time.Second).Unix())}),
		"nbf":               hs(key, map[string]any{"alg": "HS256"}, map[string]any{"sub": "7", "exp": exp, "nbf": float64(now.Add(time.Minute).Unix())}),
		"no sub":            hs(key, map[string]any{"alg": "HS256"}, map[string]any{"exp": exp}),
		"two parts":         "a.b",
	} {
		if _, err := hsCfg.Verify(tok, now); err == nil {
			t.Errorf("%s passed", name)
		}
	}
	audCfg := &Config{Key: key, Issuer: "idp", Audience: "shop"}
	for name, c := range map[string]map[string]any{
		"wrong iss": {"sub": "7", "exp": exp, "iss": "other", "aud": "shop"},
		"wrong aud": {"sub": "7", "exp": exp, "iss": "idp", "aud": []string{"a", "b"}},
	} {
		if _, err := audCfg.Verify(hs(key, map[string]any{"alg": "HS256"}, c), now); err == nil {
			t.Errorf("%s passed", name)
		}
	}
	if _, err := audCfg.Verify(hs(key, map[string]any{"alg": "HS256"}, map[string]any{"sub": "7", "exp": exp, "iss": "idp", "aud": []string{"a", "shop"}}), now); err != nil {
		t.Errorf("an aud list naming the audience: %v", err)
	}
	if (&Config{Key: []byte("short")}).Validate() == nil || (&Config{}).Validate() == nil || (&Config{Key: key, PublicKey: &k.PublicKey}).Validate() == nil {
		t.Error("Validate passed a config that can't verify")
	}
	if !IsJWT("a.b.c") || IsJWT(Prefix+"a.b.c") || IsJWT("abc") {
		t.Error("IsJWT")
	}
}
