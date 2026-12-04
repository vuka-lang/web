package hostengine

// The loopback TCP transport (--host-tcp + $VUKA_HOST_TOKEN): what a host
// on a platform without unix sockets (Windows) uses. TCP runs everywhere,
// so these tests cover the transport on every platform's CI — no Windows
// runners needed for the engine's side of it.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// newTCPTestHost is newTestHost listening on loopback TCP: it verifies
// each connection's hello — the first frame, carrying the run's token —
// before the protocol starts, the way the host SDKs do.
func newTCPTestHost(t *testing.T, token string) *testHost {
	t.Helper()
	h := &testHost{Fake: hosttest.NewFake(hosttest.Behaviors()), token: token, conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	h.tcp = ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if !acceptHello(c, token) {
				c.Close()
				continue // a refused peer doesn't end the run: the host keeps accepting
			}
			pc := hostproto.New(c, hostproto.Serve(h.Fake))
			t.Cleanup(func() { pc.Close() })
			h.conn <- pc
		}
	}()
	return h
}

// acceptHello is the host's side of the handshake: read the first frame,
// check it is hello with the run's token (compared constant-time), and
// answer it; anything else refuses the connection, with nothing revealed.
func acceptHello(c net.Conn, token string) bool {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.SetDeadline(time.Time{})
	f, err := hostproto.ReadFrame(c)
	if err != nil || f.Method != "hello" {
		return false
	}
	var p struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(f.Params, &p) != nil {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(p.Token), []byte(token)) != 1 {
		return false
	}
	return hostproto.WriteFrame(c, hostproto.Frame{ID: f.ID, R: json.RawMessage("{}")}) == nil
}

// The engine serves over loopback TCP exactly as over a unix socket:
// hello first, then ready, then the page.
func TestTCPTransportServes(t *testing.T) {
	h := newTCPTestHost(t, "0123456789abcdef0123456789abcdef")
	base, _, _ := startEngine(t, h, Config{Manifest: manifestFile(t)}, nil)
	code, page := get(t, base+"/")
	if code != 200 || !strings.Contains(page, `<p class="count">0</p>`) {
		t.Fatalf("GET /: %d %s", code, page)
	}
	ws, html := join(t, base, "/")
	defer ws.CloseNow()
	if !strings.Contains(html, `class="count"`) {
		t.Fatalf("join: %s", html)
	}
}

// A wrong token is refused before ready: the host closes the connection
// and the engine's run ends with the hello error.
func TestTCPTransportWrongToken(t *testing.T) {
	h := newTCPTestHost(t, "the-right-token-the-right-token!")
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Config{
			HostTCP: h.tcp, HostToken: "the-wrong-token-the-wrong-token!",
			Manifest: manifestFile(t), Addr: "127.0.0.1:0",
			Log: log.New(io.Discard, "", 0), DialTimeout: 5 * time.Second,
		})
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "hello") {
			t.Fatalf("want a hello error, got %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't end on a refused token")
	}
}

// The transport flags are one or the other, and TCP needs the token.
func TestTransportConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"neither", Config{}, "no host transport"},
		{"both", Config{HostSock: "/tmp/x.sock", HostTCP: "127.0.0.1:1", HostToken: "t"}, "one or the other"},
		{"no token", Config{HostTCP: "127.0.0.1:1"}, "token"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.Log = log.New(io.Discard, "", 0)
			err := Run(context.Background(), c.cfg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}
