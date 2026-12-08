package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
)

// A live socket holds a read buffer and a write buffer for as long as it is
// open, 4 KB each by default (net/http's, which the WebSocket library keeps
// after the upgrade). Live frames are small, so the sockets get buffers of
// liveBufSize: a frame that fits goes out in one write and comes in with one
// read, and a larger one reads and writes its remainder directly.
const liveBufSize = 1024

// defaultLiveSocketBuffers is the kernel buffer of each live socket, set on
// both its directions.
const defaultLiveSocketBuffers = 32 << 10

// LiveSocketBuffers sets the kernel's send and receive buffers (SO_SNDBUF
// and SO_RCVBUF) of each live WebSocket to n bytes: 32 KB by default; 0 keeps
// the system's, which grow with the traffic of a socket and hold megabytes
// at the most. Live frames are small, and the system's defaults cost
// gigabytes of kernel memory at tens of thousands of sockets; a page of
// hundreds of kilobytes still arrives, in more round trips, and the first
// transfer of a connection is paced by TCP's slow start anyway. A value
// under 4 KB is raised to it.
func LiveSocketBuffers(n int) Option {
	return OptionFunc(func(a *App) { a.liveSockBuf = n })
}

// liveUpgrade is the response writer of a live upgrade: its Hijack gives the
// socket's reader and writer liveBufSize buffers, and sets the kernel's.
type liveUpgrade struct {
	http.ResponseWriter
	sock int
}

func (w liveUpgrade) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w liveUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	var src io.Reader = conn
	pending := 0
	if n := brw.Reader.Buffered(); n > 0 {
		b, _ := brw.Reader.Peek(n)
		pending = n
		src = io.MultiReader(bytes.NewReader(slices.Clone(b)), conn)
	}
	br := bufio.NewReaderSize(src, max(liveBufSize, pending))
	if pending > 0 {
		br.Peek(pending)
	}
	setSocketBuffers(conn, w.sock)
	return conn, bufio.NewReadWriter(br, bufio.NewWriterSize(conn, liveBufSize)), nil
}

// setSocketBuffers sets SO_SNDBUF and SO_RCVBUF of the TCP socket under c.
func setSocketBuffers(c net.Conn, n int) {
	if n <= 0 {
		return
	}
	n = max(n, 4<<10)
	for {
		switch t := c.(type) {
		case *net.TCPConn:
			t.SetReadBuffer(n)
			t.SetWriteBuffer(n)
			return
		case interface{ NetConn() net.Conn }:
			c = t.NetConn()
		default:
			return
		}
	}
}

// frames are encoded into buffers from a pool: a frame's bytes are copied out
// at their exact size, so a page holds no more than it queued.
var frameBufs = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// maxPooledFrame is the largest buffer given back to the pool: a join's frame
// of megabytes isn't kept for the next small one.
const maxPooledFrame = 64 << 10

// encodeFrame is m as the JSON of a frame (markup as markup, not <…).
func encodeFrame(m any) []byte {
	buf := frameBufs.Get().(*bytes.Buffer)
	buf.Reset()
	e := json.NewEncoder(buf)
	e.SetEscapeHTML(false)
	e.Encode(m)
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	out := make([]byte, len(b))
	copy(out, b)
	if buf.Cap() <= maxPooledFrame {
		frameBufs.Put(buf)
	}
	return out
}
