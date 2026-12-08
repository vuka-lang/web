package conformance

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Streamed responses and raw prefixes in the reference host (the stream
// and raw caps): the stream operation's chunks and the echo operation's
// body sent with body_chunk once the begin is written, one chunk
// answered before the next is sent (a window of one, which the protocol
// allows), a raw request's body read with read_body.

// refStream is a streamed response's body: the chunks' texts, or the
// request's body echoed.
type refStream struct {
	chunks []string
	echo   bool
}

func rawPrefixes(rs []conformance.RawHandler) []any {
	out := make([]any, len(rs))
	for i, r := range rs {
		m := map[string]any{"prefix": r.Prefix}
		if r.Limit != nil {
			m["limit"] = r.Limit
		}
		out[i] = m
	}
	return out
}

// streamed runs the stream and echo operations: the response begins a
// stream.
func (e *env) streamed(name string, op conformance.Op) error {
	r, _ := op[name].(map[string]any)
	res := map[string]any{"stream": true}
	if s, ok := r["status"].(float64); ok {
		res["status"] = int(s)
	}
	headers := map[string]any{}
	if hs, ok := r["headers"].(map[string]any); ok {
		for k, x := range hs {
			v, err := e.eval(x)
			if err != nil {
				return err
			}
			headers[k] = text(v)
		}
	}
	st := &refStream{}
	switch {
	case name == "echo":
		st.echo = true
		ct := e.requestPart("header", "content-type")
		if ct == nil || ct == "" {
			ct = "application/octet-stream"
		}
		headers["Content-Type"] = ct
	case r["sse"] == true:
		headers["Content-Type"] = "text/event-stream"
	default:
		t, err := e.eval(r["type"])
		if err != nil {
			return err
		}
		if s := text(t); s != "" {
			headers["Content-Type"] = s
		}
	}
	chunks, _ := r["chunks"].([]any)
	for _, c := range chunks {
		v, err := e.eval(c)
		if err != nil {
			return err
		}
		s := text(v)
		if r["sse"] == true {
			s = "data: " + strings.ReplaceAll(s, "\n", "\ndata: ") + "\n\n"
		}
		st.chunks = append(st.chunks, s)
	}
	res["headers"] = headers
	e.out.respond = res
	e.out.stream = st
	return nil
}

// requestPart is the request's method, or one of its headers by
// lower-case name (nil when absent).
func (e *env) requestPart(what, name string) any {
	if what == "method" {
		return e.p["method"]
	}
	hs, _ := e.p["headers"].(map[string]any)
	if v, ok := hs[strings.ToLower(name)]; ok {
		return v
	}
	return nil
}

// streamOut is a call's result, its stream sent once the result is.
func (h *refHost) streamOut(e *env, res map[string]any) any {
	st := e.out.stream
	if st == nil {
		return res
	}
	req := str(e.p["req"])
	return hostproto.AfterWrite(res, func() { go h.pump(req, st) })
}

// pump sends a stream's body, a chunk at a time, stopping at an error
// (the stream gone).
func (h *refHost) pump(req string, st *refStream) {
	ctx := context.Background()
	seq := int64(0)
	send := func(data []byte, end bool) bool {
		c := host.BodyChunk{Req: req, Seq: seq, Data: base64.StdEncoding.EncodeToString(data), End: end}
		seq++
		return h.engine().Call(ctx, "body_chunk", c, nil) == nil
	}
	if st.echo {
		for {
			var r host.ReadBodyResult
			if err := h.engine().Call(ctx, "read_body", host.ReadBodyRequest{Req: req}, &r); err != nil {
				send(nil, true)
				return
			}
			b, _ := base64.StdEncoding.DecodeString(r.Data)
			if len(b) > 0 && !send(b, false) {
				return
			}
			if r.EOF {
				send(nil, true)
				return
			}
		}
	}
	for _, c := range st.chunks {
		if !send([]byte(c), false) {
			return
		}
	}
	send(nil, true)
}

// rawCall answers request_raw — the raw handler whose prefix the engine
// named — and stream_cancel (the reference host's streams end by
// themselves: a chunk after the cancel is gone).
func (h *refHost) rawCall(ctx context.Context, method string, p params) (any, error) {
	if method == "stream_cancel" {
		return map[string]any{}, nil
	}
	prefix := str(p["prefix"])
	for _, r := range h.app.Raw {
		if r.Prefix != prefix {
			continue
		}
		e := h.env(ctx, p, nil, nil, "request_raw")
		e.req = p
		if err := e.run(r.Do); err != nil {
			return nil, err
		}
		res := map[string]any{"status": 204}
		if out := e.out.respond; out != nil {
			res = out
		}
		return h.streamOut(e, res), nil
	}
	return nil, &host.Error{Code: "not_found", Message: "no raw prefix " + prefix}
}
