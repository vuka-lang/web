package hostengine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Streamed responses (vuka-lang/web#192, host-engine.md "Streamed bodies
// and raw requests"). With the "stream" cap every request call carries a
// req naming its HTTP request, and a result may begin a stream: the
// engine writes the status and headers at once, then each body_chunk the
// host sends, in seq order, flushing each — and answers a chunk once it
// is written, the reply being the host's credit. A host has at most
// host.StreamWindow chunks of a stream unanswered, so the engine holds at
// most that many chunks of a stream's body whatever its size, and a slow
// client suspends the host's producer. The client going away (its
// connection closing, a write stalling past streamStall) aborts the
// stream and sends stream_cancel to the connection that answered the
// call; that connection closing aborts it too.
//
// Streams share the host's connections: a stream's frames interleave with
// the other calls on the connection that answered its call, and the call
// — counted in the pool's flight, and against a process's concurrency —
// ends at the begin, so an open stream takes no call slot and holds no
// session's order.
//
// The same registry keeps a raw request's body for read_body (raw.go).

// streamStall is how long one write of a stream may take before its
// client counts as gone.
const streamStall = 60 * time.Second

// streams is the engine's requests in flight that a host may stream to or
// read the body of, by req.
type streams struct {
	enabled bool  // the host declared "stream"
	maxBody int64 // a raw request's body cap (server.max_body); 0: none
	logf    func(format string, args ...any)

	mu      sync.Mutex
	next    uint64
	live    map[string]*stream
	closing bool
}

func newStreams(enabled bool, maxBody int64, logf func(string, ...any)) *streams {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &streams{enabled: enabled, maxBody: maxBody, logf: logf, live: map[string]*stream{}}
}

type streamsKey struct{}

// streamsOption puts the registry on every request's context, where the
// endpoints and the raw prefixes find it.
func streamsOption(s *streams) web.Option {
	return web.OptionFunc(func(app *web.App) {
		app.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), streamsKey{}, s)))
			})
		})
	})
}

func streamsOf(ctx context.Context) *streams {
	s, _ := ctx.Value(streamsKey{}).(*streams)
	return s
}

// stream is one request's: its chunks' order and its body.
type stream struct {
	id  string
	reg *streams

	mu     sync.Mutex
	cond   *sync.Cond
	next   int64         // the next chunk's seq to apply
	over   bool          // the stream ended: chunks are gone
	done   chan struct{} // closed when over
	chunks chan *chunkIn // to the request's goroutine, which writes them
	event  bool          // an event stream: shutdown ends it cleanly
	ended  chan struct{} // closed by shutdown for an event stream

	// the request's body, for read_body (raw.go)
	rmu  sync.Mutex
	body io.Reader
	eof  bool
}

type chunkIn struct {
	c    host.BodyChunk
	data []byte
	done chan error
}

var errGone = &host.Error{Code: "gone", Message: "the stream ended: its client went away, or it was cancelled or done"}

// open registers a request; nil when the engine is stopping.
func (s *streams) open() *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	st := &stream{id: "r" + strconv.FormatUint(s.next, 36), reg: s, done: make(chan struct{}), chunks: make(chan *chunkIn), ended: make(chan struct{})}
	st.cond = sync.NewCond(&st.mu)
	s.live[st.id] = st
	return st
}

func (s *streams) get(id string) *stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.live[id]
}

// close ends st: its chunks waiting, and any later, are gone.
func (st *stream) close() {
	st.reg.mu.Lock()
	delete(st.reg.live, st.id)
	st.reg.mu.Unlock()
	st.mu.Lock()
	if !st.over {
		st.over = true
		close(st.done)
		st.cond.Broadcast()
	}
	st.mu.Unlock()
}

// shutdown ends the event streams cleanly as the server shuts down, as a
// Go app's live event streams close: their clients reconnect elsewhere.
// Other streams (downloads) run on until the shutdown's deadline.
func (s *streams) shutdown() {
	s.mu.Lock()
	s.closing = true
	var evs []*stream
	for _, st := range s.live {
		st.mu.Lock()
		if st.event {
			evs = append(evs, st)
		}
		st.mu.Unlock()
	}
	s.mu.Unlock()
	for _, st := range evs {
		st.end()
	}
}

// end ends an event stream cleanly (shutdown), once.
func (st *stream) end() {
	st.mu.Lock()
	defer st.mu.Unlock()
	select {
	case <-st.ended:
	default:
		close(st.ended)
	}
}

// count is how many requests are in flight.
func (s *streams) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.live)
}

// call answers the host's body_chunk and read_body.
func (s *streams) call(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if s == nil {
		return nil, &host.Error{Code: "not_ready", Message: method + " before ready was answered"}
	}
	switch method {
	case "body_chunk":
		var c host.BodyChunk
		if err := decodeParams(params, &c); err != nil {
			return nil, err
		}
		return nil, s.chunk(ctx, c)
	case "read_body":
		var p host.ReadBodyRequest
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		return s.readBody(p)
	}
	return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
}

// chunk applies one body_chunk: in seq order, within the window, once the
// request's goroutine wrote it.
func (s *streams) chunk(ctx context.Context, c host.BodyChunk) error {
	if !s.enabled {
		return &host.Error{Code: "unknown_method", Message: `body_chunk: the host didn't declare the "stream" cap`}
	}
	st := s.get(c.Req)
	if st == nil {
		return errGone
	}
	bad := func(format string, args ...any) error {
		st.close()
		return &host.Error{Code: "bad_params", Message: "body_chunk: " + fmt.Sprintf(format, args...)}
	}
	data, err := base64.StdEncoding.DecodeString(c.Data)
	switch {
	case err != nil:
		return bad("data isn't standard base64: %v", err)
	case len(data) > host.MaxChunk:
		return bad("a chunk of %d bytes, over the %d-byte cap", len(data), host.MaxChunk)
	case c.Error != nil && !c.End, len(c.Trailers) > 0 && !c.End:
		return bad("error and trailers come with end")
	case c.Seq < 0:
		return bad("seq %d", c.Seq)
	}
	for name, v := range c.Trailers {
		if err := host.CheckHeaderName(name); err != nil {
			return bad("trailer: %v", err)
		}
		if host.IsHopByHop(name) || framing(name) {
			return bad("trailer %s: framing isn't a trailer's", name)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return bad("trailer %s: a control character in its value", name)
		}
	}
	st.mu.Lock()
	for !st.over && st.next != c.Seq {
		switch {
		case c.Seq < st.next:
			st.mu.Unlock()
			return bad("seq %d came already", c.Seq)
		case c.Seq >= st.next+host.StreamWindow:
			st.mu.Unlock()
			st.close()
			return &host.Error{Code: "window", Message: fmt.Sprintf("body_chunk: seq %d is past the window: %d chunks may be unanswered, and %d is the next", c.Seq, host.StreamWindow, st.next)}
		}
		st.cond.Wait()
	}
	over := st.over
	st.mu.Unlock()
	if over {
		return errGone
	}
	in := &chunkIn{c: c, data: data, done: make(chan error, 1)}
	select {
	case st.chunks <- in:
	case <-st.done:
		return errGone
	case <-ctx.Done():
		return errGone
	}
	select {
	case err = <-in.done:
	case <-st.done:
		select {
		case err = <-in.done:
		default:
			err = errGone
		}
	}
	st.mu.Lock()
	st.next++
	st.cond.Broadcast()
	st.mu.Unlock()
	return err
}

// framing reports whether a header is the response's framing, which only
// the engine sets.
func framing(name string) bool {
	switch strings.ToLower(name) {
	case "content-length", "content-encoding", "content-type", "content-range":
		return true
	}
	return false
}

// call is a request call that may begin a stream: its req, and the
// connection that answered it.
type streamCall struct {
	st    *stream
	note  *hostproto.ConnNote
	began bool // the result began a stream
	taken bool // and the request's goroutine is writing it
}

// startStream registers r's request when the host streams, giving its
// req to the call (*req) and the context the call is made with; nil
// without the stream cap. done must follow.
func startStream(r *http.Request, req *string) (context.Context, *streamCall) {
	s := streamsOf(r.Context())
	if s == nil || !s.enabled {
		return r.Context(), nil
	}
	st := s.open()
	*req = st.id
	ctx, note := hostproto.WithConnNote(r.Context())
	return ctx, &streamCall{st: st, note: note}
}

// done ends the request's stream: a stream begun and never written (the
// response failed before) is cancelled in the host.
func (sc *streamCall) done() {
	if sc == nil {
		return
	}
	sc.st.close()
	if sc.began && !sc.taken {
		sc.cancel()
	}
}

// cancel tells the stream's connection the stream ended.
func (sc *streamCall) cancel() {
	if c := sc.note.Conn(); c != nil {
		c.NotifyAsync("stream_cancel", host.StreamCancel{Req: sc.st.id})
	}
}

// eventStream reports whether a Content-Type is an event stream's.
func eventStream(ctype string) bool {
	mt, _, _ := mime.ParseMediaType(ctype)
	return mt == "text/event-stream"
}

// checkStreamHead checks a stream's begin: no body, no 204 or 304, a
// heartbeat only for an event stream.
func checkStreamHead(status int, body *host.Body, heartbeat float64, ctype string) error {
	if body != nil {
		return fmt.Errorf(`"stream" and "body" both: a stream sends its body with body_chunk`)
	}
	if status == http.StatusNoContent || status == http.StatusNotModified {
		return fmt.Errorf("a %d has no body to stream", status)
	}
	if heartbeat != 0 && (heartbeat < 1 || heartbeat > host.MaxHeartbeat) {
		return fmt.Errorf("heartbeat %v: 1 to %d seconds", heartbeat, host.MaxHeartbeat)
	}
	if heartbeat != 0 && !eventStream(ctype) {
		return fmt.Errorf("a heartbeat is an event stream's (Content-Type text/event-stream)")
	}
	return nil
}

// errAborted is a stream cut short after its headers went out: the
// response is aborted (http.ErrAbortHandler), never ended cleanly.
var errAborted = errors.New("hostengine: the stream was aborted")

// serve writes the stream: status (headers set on w already), then its
// chunks as they come. It returns errAborted for a stream cut short, after
// cancelling it in the host when the host didn't end it itself.
func (sc *streamCall) serve(w http.ResponseWriter, r *http.Request, status int, heartbeat float64) error {
	sc.taken = true
	st := sc.st
	h := w.Header()
	declared := int64(-1)
	if cl := h.Get("Content-Length"); cl != "" {
		n, err := strconv.ParseInt(cl, 10, 64)
		if err != nil || n < 0 {
			sc.cancel()
			return fmt.Errorf("hostengine: the host's stream: Content-Length %q isn't a length", cl)
		}
		declared = n
	}
	if eventStream(h.Get("Content-Type")) {
		if h.Get("Cache-Control") == "" {
			h.Set("Cache-Control", "no-cache")
		}
		h.Set("X-Accel-Buffering", "no")
		st.mu.Lock()
		st.event = true
		st.mu.Unlock()
		st.reg.mu.Lock()
		closing := st.reg.closing
		st.reg.mu.Unlock()
		if closing {
			st.end()
		}
	}
	rc := http.NewResponseController(w)
	w.WriteHeader(status)
	if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		sc.cancel()
		return errAborted
	}
	if r.Method == http.MethodHead {
		sc.cancel()
		return nil
	}
	var conn <-chan struct{}
	if c := sc.note.Conn(); c != nil {
		conn = c.Done()
	}
	var beat *time.Timer
	var beats <-chan time.Time
	every := time.Duration(heartbeat * float64(time.Second))
	if every > 0 {
		beat = time.NewTimer(every)
		defer beat.Stop()
		beats = beat.C
	}
	write := func(b []byte) error {
		rc.SetWriteDeadline(time.Now().Add(streamStall))
		_, err := w.Write(b)
		if err == nil {
			err = rc.Flush()
		}
		rc.SetWriteDeadline(time.Time{})
		return err
	}
	var written int64
	for {
		select {
		case in := <-st.chunks:
			if len(in.data) > 0 {
				written += int64(len(in.data))
				if declared >= 0 && written > declared {
					in.done <- errGone
					sc.cancel()
					st.reg.logf("%s %s: the host's stream passed its Content-Length (%d)", r.Method, r.URL.Path, declared)
					return errAborted
				}
				if err := write(in.data); err != nil {
					in.done <- errGone
					sc.cancel()
					return errAborted
				}
			}
			if !in.c.End {
				in.done <- nil
				if beat != nil {
					beat.Reset(every)
				}
				continue
			}
			in.done <- nil
			if e := in.c.Error; e != nil {
				st.reg.logf("%s %s: the host's stream failed: %s: %s", r.Method, r.URL.Path, cmpCode(e.Code), e.Message)
				return errAborted
			}
			if declared >= 0 && written != declared {
				st.reg.logf("%s %s: the host's stream ended at %d bytes of its Content-Length %d", r.Method, r.URL.Path, written, declared)
				return errAborted
			}
			if len(in.c.Trailers) > 0 && declared < 0 {
				for name, v := range in.c.Trailers {
					h.Set(http.TrailerPrefix+name, v)
				}
			}
			return nil
		case <-beats:
			if err := write([]byte(":\n\n")); err != nil {
				sc.cancel()
				return errAborted
			}
			beat.Reset(every)
		case <-st.done: // the host broke the protocol (bad_params, window)
			sc.cancel()
			return errAborted
		case <-st.ended: // shutdown: an event stream ends cleanly
			sc.cancel()
			return nil
		case <-r.Context().Done():
			sc.cancel()
			return errAborted
		case <-conn:
			st.reg.logf("%s %s: the host's connection closed during its stream", r.Method, r.URL.Path)
			return errAborted
		}
	}
}

// abort ends a handler whose stream was cut short: the response is
// aborted, so its client sees it fail rather than end.
func abort(err error) error {
	if errors.Is(err, errAborted) {
		panic(http.ErrAbortHandler)
	}
	return err
}

// readBody answers read_body: the next bytes of a raw request's body.
func (s *streams) readBody(p host.ReadBodyRequest) (host.ReadBodyResult, error) {
	st := s.get(p.Req)
	if st == nil {
		return host.ReadBodyResult{}, &host.Error{Code: "gone", Message: "read_body: no request " + strconv.Quote(p.Req) + " in flight: its call and stream are done"}
	}
	max := p.Max
	if max <= 0 || max > host.MaxChunk {
		if max < 0 {
			return host.ReadBodyResult{}, &host.Error{Code: "bad_params", Message: "read_body: max is 1 or more"}
		}
		max = host.MaxChunk
	}
	st.rmu.Lock()
	defer st.rmu.Unlock()
	if st.body == nil || st.eof {
		return host.ReadBodyResult{EOF: true}, nil
	}
	buf := make([]byte, max)
	n, err := io.ReadAtLeast(st.body, buf, 1)
	switch {
	case err == nil:
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		st.eof = true
	default:
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return host.ReadBodyResult{}, &host.Error{Code: "too_large", Message: fmt.Sprintf("read_body: the body is over the app's limit of %d bytes (server.max_body)", mbe.Limit)}
		}
		return host.ReadBodyResult{}, &host.Error{Code: "gone", Message: "read_body: the body couldn't be read: " + err.Error()}
	}
	return host.ReadBodyResult{Data: base64.StdEncoding.EncodeToString(buf[:n]), EOF: st.eof}, nil
}

// serveStreamed writes an endpoint's streamed response: its status and
// headers checked as a body's are — the endpoint allowlist, plus
// Content-Length — then its chunks.
func serveStreamed(w http.ResponseWriter, r *http.Request, res host.Response, sc *streamCall) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("hostengine: the host's endpoint stream: "+format, args...)
	}
	if sc == nil {
		return refuse(`"stream" from a host that didn't declare the "stream" cap`)
	}
	sc.began = true
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	if status < 200 || status > 599 {
		return refuse("status %d, not 200–599", status)
	}
	ctype := ""
	for name, v := range res.Headers {
		lower := strings.ToLower(name)
		if !ResponseHeaders[lower] && lower != "content-length" {
			return refuse("header %s, which an endpoint can't set", name)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return refuse("header %s: a control character in its value", name)
		}
		if lower == "location" && status != http.StatusCreated && (status < 300 || status > 399) {
			return refuse("Location with status %d (only 201 and 3xx)", status)
		}
		if lower == "content-type" {
			ctype = v
		}
	}
	if err := checkStreamHead(status, res.Body, res.Heartbeat, ctype); err != nil {
		return refuse("%v", err)
	}
	h := w.Header()
	for name, v := range res.Headers {
		h.Set(name, v)
	}
	if ctype == "" {
		h.Set("Content-Type", "application/octet-stream")
	}
	return sc.serve(w, r, status, res.Heartbeat)
}
