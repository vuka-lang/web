// Package hostproto is host protocol v0 (vuka-lang/vuka
// docs/design/host-engine.md, "Host protocol v0"): framed JSON over a
// stream — a unix socket between the engine and a host process — with
// requests from both sides, each answered by id.
//
// A frame is a 4-byte big-endian length followed by one JSON object. A
// request is {"id", "method", "params"}; its reply repeats the id with
// "r" (the result) or "err" ({"code", "message"}). Ids are unique per
// sender, so a frame carrying "method" is the peer's request and one
// without is a reply to one of ours. Requests interleave and replies may
// come in any order.
//
// Conn is one end. Bridge is the engine's calls of the host over a Conn:
// a live/host.HostBridge.
package hostproto

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/vuka-lang/ui/v2/live/host"
)

// MaxFrame is the largest frame body either side may send: a longer one
// is a protocol error, and the connection closes.
const MaxFrame = 64 << 20

// Frame is one message: a request (Method set) or a reply (R or Err).
type Frame struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	R      json.RawMessage `json:"r,omitempty"`
	Err    *host.Error     `json:"err,omitempty"`
}

// IsRequest reports whether f is a request.
func (f *Frame) IsRequest() bool { return f.Method != "" }

// wireFrame is a frame as read: what is present, to check its shape.
type wireFrame struct {
	ID     *uint64         `json:"id"`
	Method *string         `json:"method"`
	Params json.RawMessage `json:"params"`
	R      json.RawMessage `json:"r"`
	Err    *host.Error     `json:"err"`
}

// ErrFrame is a frame that breaks the framing or the frame shape.
var ErrFrame = errors.New("hostproto: bad frame")

// ReadFrame reads one frame. io.EOF is the stream ending between frames;
// a stream ending inside one is io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (Frame, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxFrame {
		return Frame{}, fmt.Errorf("%w: %d bytes, more than %d", ErrFrame, n, MaxFrame)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return DecodeFrame(body)
}

// DecodeFrame is the frame of one frame body (the JSON object after the
// length).
func DecodeFrame(body []byte) (Frame, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return Frame{}, fmt.Errorf("%w: not a JSON object", ErrFrame)
	}
	var w wireFrame
	if err := json.Unmarshal(body, &w); err != nil {
		return Frame{}, fmt.Errorf("%w: %v", ErrFrame, err)
	}
	if w.ID == nil {
		return Frame{}, fmt.Errorf("%w: no id", ErrFrame)
	}
	f := Frame{ID: *w.ID, Params: w.Params, R: w.R, Err: w.Err}
	if w.Method != nil {
		if *w.Method == "" {
			return Frame{}, fmt.Errorf("%w: id %d: an empty method", ErrFrame, f.ID)
		}
		if w.R != nil || w.Err != nil {
			return Frame{}, fmt.Errorf("%w: id %d: a request with a reply's r or err", ErrFrame, f.ID)
		}
		f.Method = *w.Method
		return f, nil
	}
	if (w.R == nil) == (w.Err == nil) {
		return Frame{}, fmt.Errorf(`%w: id %d: a reply has "r" or "err", one of them`, ErrFrame, f.ID)
	}
	return f, nil
}

// WriteFrame writes f as one frame.
func WriteFrame(w io.Writer, f Frame) error {
	body, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writeBody(w, body)
}

func writeBody(w io.Writer, body []byte) error {
	if len(body) > MaxFrame {
		return fmt.Errorf("%w: %d bytes, more than %d", ErrFrame, len(body), MaxFrame)
	}
	buf := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body)))
	_, err := w.Write(append(buf, body...))
	return err
}

// ErrClosed is a call on a closed connection, or one the connection
// closed under: its reply never comes.
var ErrClosed = errors.New("hostproto: the connection is closed")

// Handler answers the peer's requests: the result (marshalled as the
// reply's "r"; nil is {}) or an error (the reply's "err": an *host.Error's
// code and message, else code "internal" and the error's text). Each
// request runs on its own goroutine; ctx ends when the connection closes.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// Conn is one end of a host protocol connection. Its methods are safe
// for concurrent use.
type Conn struct {
	rw      io.ReadWriteCloser
	handler Handler

	wmu  sync.Mutex // one frame written at a time
	werr error      // guarded by wmu: the write that failed, failing every later one

	mu      sync.Mutex
	next    uint64
	pending map[uint64]chan reply
	closed  bool
	err     error // why it closed

	running int           // handlers not done replying, and NotifyAsync's sends
	idle    chan struct{} // closed when running drops to 0

	done   chan struct{}
	ctx    context.Context // the handlers'
	cancel context.CancelFunc
}

type reply struct {
	f   Frame
	err error
}

// New is a connection over rw, reading frames until rw ends or Close: the
// peer's requests go to h (nil answers every one with an unknown_method
// error), its replies to the calls waiting for them.
func New(rw io.ReadWriteCloser, h Handler) *Conn {
	c := &Conn{rw: rw, handler: h, pending: map[uint64]chan reply{}, done: make(chan struct{})}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	go c.read()
	return c
}

// Done is closed once the connection is.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is why the connection closed: ErrClosed for Close, io.EOF for the
// peer closing between frames, else the read or protocol error; nil
// while it is open.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close closes the connection now: calls waiting for replies fail with
// ErrClosed, and handlers still running can't reply.
func (c *Conn) Close() error {
	c.shut(ErrClosed)
	return nil
}

// Drain closes the connection once the handlers running have written
// their replies and NotifyAsync's requests are written, or when ctx ends.
func (c *Conn) Drain(ctx context.Context) error {
	c.mu.Lock()
	idle := c.idle
	if c.running == 0 {
		idle = closedChan
	}
	c.mu.Unlock()
	var err error
	select {
	case <-idle:
	case <-ctx.Done():
		err = ctx.Err()
	}
	c.shut(ErrClosed)
	return err
}

// Pending is the work Drain waits for now: the peer's requests not yet
// replied to, and NotifyAsync's requests not yet written.
func (c *Conn) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running
}

func (c *Conn) shut(why error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed, c.err = true, why
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	c.rw.Close()
	c.cancel()
	for _, ch := range pending {
		ch <- reply{err: ErrClosed}
	}
	close(c.done)
}

func (c *Conn) read() {
	for {
		f, err := ReadFrame(c.rw)
		if err != nil {
			c.shut(err)
			return
		}
		if f.IsRequest() {
			c.busy()
			go c.serve(f)
			continue
		}
		c.mu.Lock()
		ch := c.pending[f.ID]
		delete(c.pending, f.ID)
		c.mu.Unlock()
		if ch != nil { // else a reply nobody waits for: a notification's, a call given up
			ch <- reply{f: f}
		}
	}
}

var closedChan = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// busy counts work Drain waits for; unbusy ends it.
func (c *Conn) busy() {
	c.mu.Lock()
	if c.running == 0 {
		c.idle = make(chan struct{})
	}
	c.running++
	c.mu.Unlock()
}

func (c *Conn) unbusy() {
	c.mu.Lock()
	if c.running--; c.running == 0 {
		close(c.idle)
	}
	c.mu.Unlock()
}

func (c *Conn) serve(f Frame) {
	defer c.unbusy()
	out := Frame{ID: f.ID}
	var res any
	var err error
	if c.handler == nil {
		err = &host.Error{Code: "unknown_method", Message: "no method " + f.Method}
	} else {
		res, err = c.handler(c.ctx, f.Method, f.Params)
	}
	if err == nil {
		if out.R, err = marshalResult(res); err != nil {
			err = fmt.Errorf("the result of %s: %w", f.Method, err)
		}
	}
	if err != nil {
		out.R = nil
		out.Err = asError(err)
	}
	c.write(out)
	if w, ok := res.(written); ok && out.Err == nil {
		w.written() // AfterWrite (pool.go)
	}
}

func marshalResult(res any) (json.RawMessage, error) {
	if res == nil {
		return json.RawMessage(`{}`), nil
	}
	b, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(b, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	return b, nil
}

// asError is err as an err frame's body.
func asError(err error) *host.Error {
	var he *host.Error
	if errors.As(err, &he) {
		return he
	}
	return &host.Error{Code: "internal", Message: err.Error()}
}

// write writes one frame. A failed write breaks writing only: later
// writes fail with its error, but the connection stays open for reading,
// so replies the peer sent before it went away still reach their calls —
// the calls waiting fail when the reader reaches the end of what was
// sent, not before.
func (c *Conn) write(f Frame) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.werr != nil {
		return c.werr
	}
	if err := WriteFrame(c.rw, f); err != nil {
		if !errors.Is(err, ErrFrame) {
			c.werr = err
		}
		return err
	}
	return nil
}

// Call sends the request method with params and decodes its reply's
// result into result (nil: not decoded). An err reply is an *host.Error.
// ctx ending gives up waiting; the reply, if it comes, is dropped.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	noteConn(ctx, c) // stream.go
	id, ch, err := c.start()
	if err != nil {
		return err
	}
	if err := c.send(id, method, params); err != nil {
		c.forget(id)
		return err
	}
	select {
	case rp := <-ch:
		if rp.err != nil {
			return rp.err
		}
		if rp.f.Err != nil {
			return rp.f.Err
		}
		if result != nil {
			if err := json.Unmarshal(rp.f.R, result); err != nil {
				return fmt.Errorf("hostproto: the result of %s: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	}
}

// Notify sends the request method without waiting for its reply, which
// is dropped when it comes: the protocol's fire-and-forget calls.
func (c *Conn) Notify(method string, params any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	c.next++
	id := c.next
	c.mu.Unlock()
	return c.send(id, method, params)
}

// NotifyAsync is Notify on its own goroutine: it returns at once, and
// Drain waits for the request to be written.
func (c *Conn) NotifyAsync(method string, params any) {
	c.busy()
	go func() {
		defer c.unbusy()
		c.Notify(method, params)
	}()
}

func (c *Conn) start() (uint64, chan reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, nil, ErrClosed
	}
	c.next++
	ch := make(chan reply, 1)
	c.pending[c.next] = ch
	return c.next, ch, nil
}

func (c *Conn) forget(id uint64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Conn) send(id uint64, method string, params any) error {
	p, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("hostproto: the params of %s: %w", method, err)
	}
	return c.write(Frame{ID: id, Method: method, Params: p})
}
