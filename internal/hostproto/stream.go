package hostproto

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Streamed bodies and raw prefixes (vuka-lang/web#192): the caps, the
// request_raw call, and which connection answered a call — a stream's
// chunks come over it, and its cancel goes to it.

// CapStream is the "stream" cap: request calls carry "req", and their
// results may begin a stream whose chunks the host sends with body_chunk.
const CapStream = "stream"

// CapRaw is the "raw" cap: the host answers request_raw, the manifest's
// raw prefixes, and reads their bodies with read_body.
const CapRaw = "raw"

var _ host.RawBridge = Bridge{}

// ErrNoRaw is RequestRaw's error for a host that didn't declare the raw
// capability.
var ErrNoRaw = &host.Error{Code: "unknown_method", Message: `the host answers no raw prefixes (no "raw" in ready's caps)`}

// RequestRaw is one request under a raw prefix: the request_raw call,
// waiting for the host's response.
func (b Bridge) RequestRaw(ctx context.Context, req host.RawRequest) (host.RawResponse, error) {
	if !b.Caps.Raw {
		return host.RawResponse{}, ErrNoRaw
	}
	var res host.RawResponse
	err := b.C.Call(ctx, "request_raw", req, &res)
	return res, err
}

func serveRaw(ctx context.Context, b host.HostBridge, params json.RawMessage) (any, bool, error) {
	rb, ok := b.(host.RawBridge)
	if !ok {
		return nil, false, nil
	}
	var req host.RawRequest
	if err := unmarshal(params, &req); err != nil {
		return nil, true, err
	}
	res, err := rb.RequestRaw(ctx, req)
	return res, true, err
}

// ConnNote records the connection a call went over: a stream's chunks
// arrive on it, and its cancel is sent to it.
type ConnNote struct {
	mu sync.Mutex
	c  *Conn
}

// Conn is the connection the call made under the note's context went
// over; nil before one was.
func (n *ConnNote) Conn() *Conn {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.c
}

type connNoteKey struct{}

// WithConnNote is ctx noting the connection a call made under it goes
// over (Conn.Call, and so a Pool's): the last one, for a call retried.
func WithConnNote(ctx context.Context) (context.Context, *ConnNote) {
	n := &ConnNote{}
	return context.WithValue(ctx, connNoteKey{}, n), n
}

// AdoptConnNote is child carrying parent's ConnNote — so a wrapper (the
// call timeout's) that runs a call under a context of its own keeps
// filling the note the caller above it holds (a stream's) — or a fresh
// one when parent carries none.
func AdoptConnNote(parent, child context.Context) (context.Context, *ConnNote) {
	n, ok := parent.Value(connNoteKey{}).(*ConnNote)
	if !ok {
		n = &ConnNote{}
	}
	return context.WithValue(child, connNoteKey{}, n), n
}

func noteConn(ctx context.Context, c *Conn) {
	if n, ok := ctx.Value(connNoteKey{}).(*ConnNote); ok {
		n.mu.Lock()
		n.c = c
		n.mu.Unlock()
	}
}
