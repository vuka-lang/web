package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type hijackProbe struct {
	liveUpgrade
	conn chan net.Conn
}

func (p hijackProbe) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, brw, err := p.liveUpgrade.Hijack()
	p.conn <- c
	return c, brw, err
}

func echoServer(t *testing.T, sock int) (*httptest.Server, chan net.Conn) {
	conns := make(chan net.Conn, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(hijackProbe{liveUpgrade{w, sock}, conns}, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		ws.SetReadLimit(1 << 20)
		for {
			typ, b, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			if ws.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, conns
}

func TestLiveSocketEchoesAcrossBufferSizes(t *testing.T) {
	srv, _ := echoServer(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	for _, n := range []int{0, 1, 100, liveBufSize - 8, liveBufSize, liveBufSize + 1, 3 * liveBufSize, 200 << 10} {
		msg := bytes.Repeat([]byte{'a' + byte(n%26)}, n)
		if err := c.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatalf("%d bytes: write: %v", n, err)
		}
		_, got, err := c.Read(ctx)
		if err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("%d bytes: echoed %d bytes, %v", n, len(got), err)
		}
	}
}

// A client that sends its first message in the same write as its upgrade
// request leaves it in the buffer net/http read it into: the socket's new
// reader must still deliver it.
func TestLiveSocketKeepsBytesBufferedBeforeTheUpgrade(t *testing.T) {
	srv, _ := echoServer(t, 0)
	nc, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	payload := bytes.Repeat([]byte("x"), 3000) // more than the reader holds
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	var req bytes.Buffer
	req.WriteString("GET / HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + key + "\r\n\r\n")
	mask := [4]byte{1, 2, 3, 4}
	req.Write([]byte{0x81, 0x80 | 126})
	req.Write(binary.BigEndian.AppendUint16(nil, uint16(len(payload))))
	req.Write(mask[:])
	for i, b := range payload {
		req.WriteByte(b ^ mask[i%4])
	}
	if _, err := nc.Write(req.Bytes()); err != nil {
		t.Fatal(err)
	}
	nc.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(nc)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	head := make([]byte, 4)
	if _, err := br.Read(head[:2]); err != nil || head[0] != 0x81 || head[1] != 126 {
		t.Fatalf("echo header %x: %v", head[:2], err)
	}
	var n [2]byte
	if _, err := br.Read(n[:]); err != nil || int(binary.BigEndian.Uint16(n[:])) != len(payload) {
		t.Fatalf("echo length %x: %v", n, err)
	}
}

func sockBufs(t *testing.T, c net.Conn) (snd, rcv int) {
	t.Helper()
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	rc.Control(func(fd uintptr) {
		snd, _ = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_SNDBUF)
		rcv, _ = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	})
	return
}

func TestLiveSocketBuffersAreSet(t *testing.T) {
	system, sconns := echoServer(t, 0)
	small, conns := echoServer(t, 16<<10)
	open := func(srv *httptest.Server) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.CloseNow() })
	}
	open(system)
	open(small)
	ssnd, srcv := sockBufs(t, <-sconns)
	snd, rcv := sockBufs(t, <-conns)
	// the kernel rounds what is set (Linux doubles it) and may keep a larger
	// receive buffer than asked for on a socket that is open already (macOS)
	if snd > 64<<10 || snd >= ssnd && rcv >= srcv {
		t.Errorf("a 16 KB setting left SO_SNDBUF %d, SO_RCVBUF %d; the system's are %d and %d", snd, rcv, ssnd, srcv)
	}
}

func TestEncodeFrameDoesNotAliasThePool(t *testing.T) {
	a := encodeFrame(map[string]string{"t": "<b>x</b>"})
	b := encodeFrame(map[string]string{"t": "other"})
	if string(a) != `{"t":"<b>x</b>"}` || string(b) != `{"t":"other"}` {
		t.Fatalf("a=%s b=%s", a, b)
	}
}
