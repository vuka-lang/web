package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
)

// Endpoints: a manifest's endpoints are routes of the app beside its
// pages, each hit one request call of the host (host.RequestBridge). The
// engine binds the path parameters (a bad one is a 404, as on a page),
// passes the query, an allowlisted subset of the headers and the body
// (capped at host.MaxEndpointBody), and writes the host's response after
// checking it: its status, headers of the response allowlist only, its
// body within the cap. A bridge that isn't a RequestBridge — a host that
// didn't declare the endpoints capability — answers every endpoint 501.

// RequestHeaders are the request headers an endpoint's host sees, by
// canonical name. Credentials (Cookie, Authorization) and what a proxy
// may set (X-Forwarded-*, Forwarded) stay with the engine.
var RequestHeaders = []string{
	"Accept", "Accept-Language", "Content-Type",
	"If-Match", "If-Modified-Since", "If-None-Match", "If-Unmodified-Since",
	"Referer", "User-Agent", "X-Requested-With",
}

// ResponseHeaders are the headers a host's response may set, by lower-case
// name; any other is the engine refusing the response (500). Cookies,
// framing (Content-Length, Transfer-Encoding), CORS and the security
// headers are the engine's.
var ResponseHeaders = map[string]bool{
	"cache-control": true, "content-disposition": true, "content-language": true,
	"content-type": true, "etag": true, "expires": true, "last-modified": true,
	"location": true, "retry-after": true, "vary": true,
}

// EndpointStatus is the status of a host's err frame for a request, by
// its code; any other code is a 500.
var EndpointStatus = map[string]int{
	"bad_request":     http.StatusBadRequest,
	"unauthenticated": http.StatusUnauthorized,
	"forbidden":       http.StatusForbidden,
	"not_found":       http.StatusNotFound,
	"conflict":        http.StatusConflict,
	"invalid":         http.StatusUnprocessableEntity,
	"unknown_method":  http.StatusNotImplemented,
	"timeout":         http.StatusGatewayTimeout,
}

// registerEndpoints adds m's endpoints to app, answered by b's request
// call when b is a host.RequestBridge.
func registerEndpoints(app *web.App, m *host.Manifest, b host.HostBridge, lim *limits) {
	rb, _ := b.(host.RequestBridge)
	for _, ep := range m.Endpoints {
		ep := ep
		// the endpoint's limit: its own, else a covering API prefix's
		// budget; the app's rides resolve (ratelimit.go)
		declared, scope := ep.Limit, "e:"+ep.Method+" "+ep.Path
		if declared == nil {
			declared, scope = apiLimit(m, ep.Path)
		}
		app.Handle(ep.Method, muxPattern(ep.Path), func(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
			if err := lim.request(ctx, w, r, scope, declared); err != nil { // ratelimit.go
				return err
			}
			return serveEndpoint(w, r.WithContext(ctx), ep, rb) // ctx: the request's, which keeps its flash messages
		}, web.RouteName(ep.Name)) // routes.go
	}
}

var errNoEndpoints = &web.Error{Status: http.StatusNotImplemented, Message: "not implemented: the host serves no endpoints"}

func serveEndpoint(w http.ResponseWriter, r *http.Request, ep *host.Endpoint, rb host.RequestBridge) error {
	if rb == nil {
		return errNoEndpoints
	}
	params, err := ep.BindPath(r.PathValue)
	if err != nil {
		return err
	}
	if refused, err := gateEndpoint(w, r, ep.Auth); refused { // identity.go
		return err
	}
	body, err := requestBody(r)
	if err != nil {
		return err
	}
	req := host.Request{
		Endpoint: ep.Path,
		Method:   ep.Method,
		URL:      r.URL.RequestURI(),
		Base:     web.MountPath(r.Context(), ""), // routes.go
		Params:   params,
		Query:    r.URL.Query(),
		Headers:  map[string]string{},
		Body:     body,
	}
	for _, h := range RequestHeaders {
		if vs := r.Header.Values(h); len(vs) > 0 {
			req.Headers[strings.ToLower(h)] = strings.Join(vs, ", ")
		}
	}
	forwardAuthorization(r, req.Headers) // api.go

	// the stream cap: the call's req, its connection noted (streams.go)
	ctx, sc := startStream(r, &req.Req)
	defer sc.done()
	res, err := rb.Request(ctx, req)
	if err != nil {
		return endpointError(err)
	}
	if err := flashed(r, res); err != nil {
		return err
	}
	if res.Stream { // never revalidated nor kept: streams.go
		return abort(serveStreamed(w, r, res, sc))
	}
	if ep.Cache != nil { // pagecache.go
		if done, err := serveRevalidated(w, r, res); done {
			return err
		}
	}
	return writeResponse(w, res)
}

// endpointError is a failed request call as the endpoint's answer: an
// err frame's code its status (EndpointStatus) and its message the
// response's, any other error a 500.
func endpointError(err error) error {
	var he *host.Error
	if !errors.As(err, &he) {
		return err
	}
	if he.Code == "unknown_method" {
		return &web.Error{Status: http.StatusNotImplemented, Message: errNoEndpoints.Message, Err: err}
	}
	if st, ok := EndpointStatus[he.Code]; ok {
		return &web.Error{Status: st, Message: he.Message, Err: err}
	}
	return err
}

func tooLarge() error {
	return &web.Error{Status: http.StatusRequestEntityTooLarge, Message: fmt.Sprintf("the body is over an endpoint's limit of %d bytes", host.MaxEndpointBody)}
}

// requestBody is r's body as the request call carries it: nil when
// empty; json for a JSON media type (application/json, */*+json), the
// body checked; text for text/*, form-urlencoded, XML and JavaScript that
// is valid UTF-8; base64 for anything else.
func requestBody(r *http.Request) (*host.Body, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	if r.ContentLength > host.MaxEndpointBody {
		return nil, tooLarge()
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, host.MaxEndpointBody+1))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) { // the app's limit (server.max_body), under the endpoint's
			return nil, web.ErrBodyTooLarge
		}
		return nil, &web.Error{Status: http.StatusBadRequest, Message: "the body couldn't be read", Err: err}
	}
	if len(data) > host.MaxEndpointBody {
		return nil, tooLarge()
	}
	if len(data) == 0 {
		return nil, nil
	}
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		if !json.Valid(data) {
			return nil, &web.Error{Status: http.StatusBadRequest, Message: "the body isn't valid JSON"}
		}
		return &host.Body{Kind: host.BodyJSON, Data: data}, nil
	case textual(mt) && utf8.Valid(data):
		s, _ := json.Marshal(string(data))
		return &host.Body{Kind: host.BodyText, Data: s}, nil
	}
	s, _ := json.Marshal(data) // []byte marshals as standard base64
	return &host.Body{Kind: host.BodyBase64, Data: s}, nil
}

func textual(mt string) bool {
	switch mt {
	case "application/x-www-form-urlencoded", "application/xml", "application/javascript":
		return true
	}
	return strings.HasPrefix(mt, "text/")
}

// writeResponse writes a host's response after checking it; a response
// the engine refuses is an error (500), nothing written.
func writeResponse(w http.ResponseWriter, res host.Response) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("hostengine: the host's endpoint response: "+format, args...)
	}
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	if status < 200 || status > 599 {
		return refuse("status %d, not 200–599", status)
	}
	var data []byte
	if res.Body != nil {
		if status == http.StatusNoContent || status == http.StatusNotModified {
			return refuse("a %d has no body", status)
		}
		var err error
		if data, err = res.Body.Bytes(); err != nil {
			return refuse("%v", err)
		}
		if len(data) > host.MaxEndpointBody {
			return refuse("a body of %d bytes, over the limit of %d", len(data), host.MaxEndpointBody)
		}
	}
	h := w.Header()
	for name, v := range res.Headers {
		lower := strings.ToLower(name)
		if !ResponseHeaders[lower] {
			return refuse("header %s, which an endpoint can't set", name)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return refuse("header %s: a control character in its value", name)
		}
		if lower == "location" && status != http.StatusCreated && (status < 300 || status > 399) {
			return refuse("Location with status %d (only 201 and 3xx)", status)
		}
	}
	for name, v := range res.Headers {
		h.Set(name, v)
	}
	if res.Body != nil && h.Get("Content-Type") == "" {
		switch res.Body.Kind {
		case host.BodyJSON:
			h.Set("Content-Type", "application/json")
		case host.BodyText:
			h.Set("Content-Type", "text/plain; charset=utf-8")
		default:
			h.Set("Content-Type", "application/octet-stream")
		}
	}
	if res.Body != nil {
		h.Set("Content-Length", strconv.Itoa(len(data)))
	}
	w.WriteHeader(status)
	w.Write(data)
	return nil
}

// request is b's request call: ErrNoEndpoints's 501 when b isn't a
// RequestBridge.
func request(ctx context.Context, b host.HostBridge, req host.Request) (host.Response, error) {
	rb, ok := b.(host.RequestBridge)
	if !ok {
		return host.Response{}, &host.Error{Code: "unknown_method", Message: "the host serves no endpoints"}
	}
	return rb.Request(ctx, req)
}

// The engine's bridge wrappers pass the request call through.

func (t *tracker) Request(ctx context.Context, req host.Request) (host.Response, error) {
	return request(ctx, t.HostBridge, req)
}

func (b v0) Request(ctx context.Context, req host.Request) (host.Response, error) {
	return request(ctx, b.HostBridge, req)
}

func (l logged) Request(ctx context.Context, req host.Request) (host.Response, error) {
	r, err := request(ctx, l.HostBridge, req)
	return r, l.note("request", req.Method+" "+req.Endpoint, err)
}
