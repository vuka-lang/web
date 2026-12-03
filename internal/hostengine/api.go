package hostengine

import (
	"context"
	"net/http"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// APIs (#188): the manifest's "api" is web.TokenOnly and web.CORS for the
// host's app, the declarations a Go app makes in code. The app applies
// them before routing, as it does a Go app's: CORS preflights answered
// 204 before any middleware or gate, every answer under a CORS prefix
// saying which origin may read it; under a token-only prefix the
// request's cookies taken off before anything reads them, its answer's
// Set-Cookie dropped, and the cross-origin check lifted (no cookie rides
// along to abuse). What the engine adds: a token-only request has no
// visitor session — no cookie is minted for it (visitor.go), its visitor
// id is "" and a session write is the no_session error, but a "login"
// report still counts in the throttle (identity.go) — and its endpoint's
// host sees the Authorization header, which stays with the engine
// elsewhere. Who it comes from is the bearer credential's (tokens.go).

// apiOptions are m's API declarations as the web app's options, and the
// middleware marking a token-only request.
func apiOptions(m *host.Manifest) []web.Option {
	if len(m.API) == 0 {
		return nil
	}
	var opts []web.Option
	for _, a := range m.API {
		if a.TokenOnly {
			opts = append(opts, web.TokenOnly(a.Prefix))
		}
		if c := a.CORS; c != nil {
			age, _ := c.MaxAgeDuration() // checked with the manifest
			opts = append(opts, web.CORS(a.Prefix, web.CORSConfig{
				Origins: c.Origins, Methods: c.Methods, Headers: c.Headers,
				ExposeHeaders: c.ExposeHeaders, Credentials: c.Credentials, MaxAge: age,
			}))
		}
	}
	return append(opts, web.OptionFunc(func(app *web.App) {
		app.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if m.TokenOnlyPath(r.URL.EscapedPath()) {
					r = r.WithContext(context.WithValue(r.Context(), tokenOnlyKey{}, true))
				}
				next.ServeHTTP(w, r)
			})
		})
	}))
}

type tokenOnlyKey struct{}

// tokenOnly reports whether r is a token-only prefix's request.
func tokenOnly(r *http.Request) bool {
	v, _ := r.Context().Value(tokenOnlyKey{}).(bool)
	return v
}

// forwardAuthorization gives a token-only endpoint's host the request's
// Authorization header, which a host may verify itself (a scheme of its
// own) or name to revoke_token (a sign-out of the token it carries).
func forwardAuthorization(r *http.Request, headers map[string]string) {
	if !tokenOnly(r) {
		return
	}
	if vs := r.Header.Values("Authorization"); len(vs) > 0 {
		headers["authorization"] = strings.Join(vs, ", ")
	}
}
