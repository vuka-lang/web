package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The test binary is the engine when asked to be: the tests below run
// the command as a host SDK does, as a child process.
func TestMain(m *testing.M) {
	if os.Getenv("VUKA_ENGINE_TEST_MAIN") == "1" {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func engineCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "VUKA_ENGINE_TEST_MAIN=1")
	cmd.Stderr = testWriter{t}
	return cmd
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) {
	w.t.Logf("engine: %s", strings.TrimSpace(string(b)))
	return len(b), nil
}

// A host's lifecycle with the real command: spawn it with the socket and
// the manifest, ready, a page served, stop, exit status 0.
func TestCommandLifecycle(t *testing.T) {
	dir, err := os.MkdirTemp("", "vkc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock, manifest := filepath.Join(dir, "h.sock"), filepath.Join(dir, "app.json")
	if err := os.WriteFile(manifest, []byte(hosttest.AppManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cmd := engineCmd(t, "--host-sock", sock, "--manifest", manifest, "--addr", "127.0.0.1:0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer cmd.Process.Kill()

	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	f := hosttest.NewFake(hosttest.Behaviors())
	hc := hostproto.New(nc, hostproto.Serve(f))
	defer hc.Close()
	var ready struct{ Addr string }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hc.Call(ctx, "ready", map[string]any{"manifest": nil}, &ready); err != nil {
		t.Fatalf("ready: %v", err)
	}
	res, err := http.Get("http://" + ready.Addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), `<p class="count">0</p>`) {
		t.Fatalf("GET /: %d %s", res.StatusCode, body)
	}
	if err := hc.Call(ctx, "stop", nil, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("the engine exited: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
	// the page's session, parked for a join that never came, was
	// unmounted before stop's reply
	if len(f.CallsOf("mount")) != 1 || len(f.CallsOf("unmount")) != 1 {
		t.Fatalf("calls: %+v", f.Calls())
	}
}

// The lifecycle over the TCP transport (--host-tcp + $VUKA_HOST_TOKEN):
// the command dials the loopback listener, authenticates with hello, and
// serves exactly as over the socket. Runs on every platform, covering
// what a Windows host does.
func TestCommandLifecycleTCP(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "app.json")
	if err := os.WriteFile(manifest, []byte(hosttest.AppManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	const token = "handshake-token-handshake-token!"

	cmd := engineCmd(t, "--host-tcp", ln.Addr().String(), "--manifest", manifest, "--addr", "127.0.0.1:0")
	cmd.Env = append(cmd.Env, "VUKA_HOST_TOKEN="+token)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer cmd.Process.Kill()

	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// the hello: the engine's first frame carries the token; the empty
	// reply is the go-ahead
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	hf, err := hostproto.ReadFrame(nc)
	if err != nil || hf.Method != "hello" {
		t.Fatalf("the first frame: %+v, %v", hf, err)
	}
	var hp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(hf.Params, &hp); err != nil || hp.Token != token {
		t.Fatalf("hello's token: %q, %v", hp.Token, err)
	}
	if err := hostproto.WriteFrame(nc, hostproto.Frame{ID: hf.ID, R: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	nc.SetDeadline(time.Time{})

	f := hosttest.NewFake(hosttest.Behaviors())
	hc := hostproto.New(nc, hostproto.Serve(f))
	defer hc.Close()
	var ready struct{ Addr string }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := hc.Call(ctx, "ready", map[string]any{"manifest": nil}, &ready); err != nil {
		t.Fatalf("ready: %v", err)
	}
	res, err := http.Get("http://" + ready.Addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), `<p class="count">0</p>`) {
		t.Fatalf("GET /: %d %s", res.StatusCode, body)
	}
	if err := hc.Call(ctx, "stop", nil, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("the engine exited: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
}

// Usage errors exit 2; a host socket nobody listens on exits 1.
func TestCommandFailures(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"--nope"}, 2},
		{[]string{"--host-sock", "x", "extra"}, 2},
		{[]string{"--host-sock", filepath.Join(t.TempDir(), "missing.sock"), "--manifest", filepath.Join(t.TempDir(), "missing.json")}, 1},
		{[]string{"--host-sock", "x", "--host-tcp", "127.0.0.1:1"}, 2},
		{[]string{"--host-tcp", "127.0.0.1:1"}, 2}, // no $VUKA_HOST_TOKEN
	} {
		cmd := engineCmd(t, tc.args...)
		cmd.Env = append(cmd.Env, "VUKA_HOST_TOKEN=") // the no-token case stays one whatever the test's environment holds
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != tc.code {
			t.Errorf("%q: %v, want exit status %d", tc.args, err, tc.code)
		}
	}
}
