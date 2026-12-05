package hostengine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/textproto"
	"path"
	"reflect"
	"strconv"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Raw prefixes (vuka-lang/web#192, host-engine.md "Streamed bodies and raw
// requests"): the manifest's "raw" prefixes reach the host whole — any
// method, every header but the cookies, the body read as it arrives with
// read_body — as a Go app's own handler sees its *http.Request. The
// engine's routes win: the app's router is net/http's ServeMux as web's
// default is, and a request under a raw prefix is the host's only when no
// pattern of it — a page, an endpoint, the engine's /_vuka routes, the
// static assets — takes its path and method. Everything the app does
// before routing applies as to any route: CORS and token-only prefixes,
// bearer sign-in, the cross-origin check, security headers, compression.

// rawRouter is the app's router for a manifest with raw prefixes: web's
// ServeMux semantics, falling back to the raw handler.
type rawRouter struct {
	mux *http.ServeMux
	m   *host.Manifest
	b   host.HostBridge
	lim *limits
}

func (rr *rawRouter) Handle(method, pattern string, h http.Handler) {
	if strings.HasSuffix(pattern, "/") {
		pattern += "{$}"
	}
	rr.mux.Handle(method+" "+pattern, h)
}

func (rr *rawRouter) Param(r *http.Request, name string) string { return r.PathValue(name) }

func (rr *rawRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if raw := rr.m.RawFor(r.URL.Path); raw != nil && clean(r.URL.Path) && r.Method != http.MethodConnect && !engineOwn(r.URL.Path) {
		if _, pat := rr.mux.Handler(r); pat == "" {
			// the prefix's limit: its own, else a covering API prefix's
			// budget; the app's rides resolve (ratelimit.go)
			declared, scope := raw.Limit, "w:"+raw.Prefix
			if declared == nil {
				declared, scope = apiLimit(rr.m, r.URL.Path)
			}
			if err := rr.lim.request(r.Context(), w, r, scope, declared); err != nil {
				var we *web.Error
				errors.As(err, &we)
				http.Error(w, we.Message, we.Status)
				return
			}
			serveRaw(w, r, raw, rr.b)
			return
		}
	}
	rr.mux.ServeHTTP(w, r)
}

// engineOwn reports whether p is under the engine's own prefix, /_vuka:
// never a raw prefix's, matched or not.
func engineOwn(p string) bool { return p == "/_vuka" || strings.HasPrefix(p, "/_vuka/") }

// clean reports whether p needs none of the router's redirects.
func clean(p string) bool {
	c := path.Clean(p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c == p
}

// rawOptions route m's raw prefixes to b's request_raw call.
func rawOptions(m *host.Manifest, b host.HostBridge, lim *limits) []web.Option {
	if len(m.Raw) == 0 {
		return nil
	}
	return []web.Option{web.WithRouter(&rawRouter{mux: http.NewServeMux(), m: m, b: b, lim: lim})}
}

// RawStatus is the status of a host's err frame for a raw request beyond
// an endpoint's (EndpointStatus).
var RawStatus = map[string]int{"too_large": http.StatusRequestEntityTooLarge}

// requestHeaderSkipped are the request headers a raw prefix's host never
// sees: the cookies (the visitor is the call's) and the hop-by-hop ones.
func requestHeaderSkipped(name string) bool {
	return name == "Cookie" || host.IsHopByHop(name)
}

func serveRaw(w http.ResponseWriter, r *http.Request, raw *host.Raw, b host.HostBridge) {
	err := rawRequest(w, r, raw, b)
	if err == nil {
		return
	}
	err = abort(err) // a stream cut short: the response is aborted
	var we *web.Error
	if !errors.As(err, &we) {
		streamsOf(r.Context()).logf("%s %s: %v", r.Method, r.URL.Path, err)
		we = &web.Error{Status: http.StatusInternalServerError, Message: http.StatusText(http.StatusInternalServerError), Err: err}
	}
	msg := we.Message
	if msg == "" {
		msg = http.StatusText(we.Status)
	}
	http.Error(w, msg, we.Status)
}

func rawRequest(w http.ResponseWriter, r *http.Request, raw *host.Raw, b host.HostBridge) error {
	s := streamsOf(r.Context())
	rb, ok := b.(host.RawBridge)
	if !ok || s == nil {
		return &web.Error{Status: http.StatusNotImplemented, Message: "not implemented: the host answers no raw prefixes"}
	}
	if s.maxBody > 0 && r.ContentLength > s.maxBody {
		return web.ErrBodyTooLarge
	}
	req := host.RawRequest{
		Prefix:  raw.Prefix,
		Method:  r.Method,
		URL:     r.URL.RequestURI(),
		Path:    r.URL.Path,
		Query:   r.URL.Query(),
		Headers: map[string]string{},
		Remote:  web.ClientIP(r),
		Base:    web.MountPath(r.Context(), ""),
	}
	for name, vs := range r.Header {
		if !requestHeaderSkipped(textproto.CanonicalMIMEHeaderKey(name)) {
			req.Headers[strings.ToLower(name)] = strings.Join(vs, ", ")
		}
	}
	if r.Host != "" {
		req.Headers["host"] = r.Host
	}
	st := s.open()
	req.Req = st.id
	if r.Body != nil && r.Body != http.NoBody {
		body := r.Body
		if s.maxBody > 0 {
			body = http.MaxBytesReader(w, r.Body, s.maxBody)
		}
		st.body = body
		n := r.ContentLength
		if n < 0 {
			n = -1
		}
		req.Body = &host.RawBody{Length: n}
		// the host reads the body while its answer streams: an echo, a proxy
		http.NewResponseController(w).EnableFullDuplex()
	}
	ctx, note := hostproto.WithConnNote(r.Context())
	sc := &streamCall{st: st, note: note}
	defer sc.done()
	res, err := rb.RequestRaw(ctx, req)
	if err != nil {
		return rawError(err)
	}
	sc.began = res.Stream
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	if err := checkRawResponse(status, res, s.enabled); err != nil {
		return fmt.Errorf("hostengine: the host's raw response: %w", err)
	}
	h := w.Header()
	for name, vs := range res.Headers {
		for _, v := range vs {
			h.Add(name, v)
		}
	}
	if res.Stream {
		return sc.serve(w, r, status, res.Heartbeat)
	}
	var data []byte
	if res.Body != nil {
		if data, err = res.Body.Bytes(); err != nil {
			return fmt.Errorf("hostengine: the host's raw response: %w", err)
		}
		if len(data) > host.MaxEndpointBody {
			return fmt.Errorf("hostengine: the host's raw response: a body of %d bytes, over the limit of %d: stream it", len(data), host.MaxEndpointBody)
		}
		if h.Get("Content-Type") == "" {
			h.Set("Content-Type", defaultType(res.Body.Kind))
		}
		h.Set("Content-Length", strconv.Itoa(len(data)))
	}
	w.WriteHeader(status)
	w.Write(data)
	return nil
}

// rawError is a failed request_raw call as the answer: an endpoint's
// codes, and too_large.
func rawError(err error) error {
	var he *host.Error
	if errors.As(err, &he) {
		if st, ok := RawStatus[he.Code]; ok {
			return &web.Error{Status: st, Message: he.Message, Err: err}
		}
	}
	if errors.Is(err, hostproto.ErrNoRaw) {
		return &web.Error{Status: http.StatusNotImplemented, Message: "not implemented: the host answers no raw prefixes", Err: err}
	}
	return endpointError(err)
}

func defaultType(k host.BodyKind) string {
	switch k {
	case host.BodyJSON:
		return "application/json"
	case host.BodyText:
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}

// checkRawResponse checks a raw response: its status, its headers (any
// but the hop-by-hop ones and the engine's own session cookie;
// Content-Length only with a stream), a body or a stream.
func checkRawResponse(status int, res host.RawResponse, streams bool) error {
	if status < 200 || status > 599 {
		return fmt.Errorf("status %d, not 200–599", status)
	}
	if res.Stream && !streams {
		return fmt.Errorf(`"stream" from a host that didn't declare the "stream" cap`)
	}
	ctype := ""
	for name, vs := range res.Headers {
		if err := host.CheckHeaderName(name); err != nil {
			return err
		}
		c := textproto.CanonicalMIMEHeaderKey(name)
		if host.IsHopByHop(c) {
			return fmt.Errorf("header %s: hop-by-hop, the engine's", name)
		}
		if c == "Content-Length" && !res.Stream {
			return fmt.Errorf("header Content-Length: the engine sets it for a body (only a stream declares one)")
		}
		for _, v := range vs {
			if strings.ContainsAny(v, "\r\n\x00") {
				return fmt.Errorf("header %s: a control character in its value", name)
			}
			if c == "Set-Cookie" && strings.HasPrefix(strings.TrimSpace(v), VisitorCookie+"=") {
				return fmt.Errorf("header Set-Cookie: %s is the engine's session cookie", VisitorCookie)
			}
		}
		if c == "Content-Type" && len(vs) > 0 {
			ctype = vs[0]
		}
	}
	if res.Body != nil && (status == http.StatusNoContent || status == http.StatusNotModified) {
		return fmt.Errorf("a %d has no body", status)
	}
	if res.Stream {
		return checkStreamHead(status, res.Body, res.Heartbeat, ctype)
	}
	if res.Heartbeat != 0 {
		return fmt.Errorf("a heartbeat is a stream's")
	}
	return nil
}

// requestRaw is b's request_raw call: unknown_method when b isn't a
// RawBridge.
func requestRaw(ctx context.Context, b host.HostBridge, req host.RawRequest) (host.RawResponse, error) {
	rb, ok := b.(host.RawBridge)
	if !ok {
		return host.RawResponse{}, hostproto.ErrNoRaw
	}
	return rb.RequestRaw(ctx, req)
}

// The engine's bridge wrappers pass the request_raw call through; the
// visitor's gives the call its visitor, read only.

func (t *tracker) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	return requestRaw(ctx, t.HostBridge, req)
}

func (b v0) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	return requestRaw(ctx, b.HostBridge, req)
}

func (l logged) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	r, err := requestRaw(ctx, l.HostBridge, req)
	return r, l.note("request_raw", req.Method+" "+req.Path, err)
}

func (b visitorBridge) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	ctx, done := b.v.begin(ctx)
	defer done()
	var err error
	if req.Visitor, err = b.v.visitor(ctx); err != nil {
		return host.RawResponse{}, err
	}
	return requestRaw(ctx, b.HostBridge, req)
}

// rawMaxBody is a raw request's body cap: the app's server.max_body
// (serversettings.go), 32 MiB when unset as web's default; 0 for none.
func rawMaxBody(cfg Config, hosted bool) int64 {
	n := cfg.MaxBody
	if n == 0 && hosted {
		if v, ok, err := setting(keyMaxBody, reflect.TypeFor[int64]()); err == nil && ok {
			n = v.(int64)
		}
	}
	switch {
	case n == 0:
		return 32 << 20
	case n < 0:
		return 0
	}
	return n
}
