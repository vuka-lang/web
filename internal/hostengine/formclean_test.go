package hostengine

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

// A form the host checks (the clean call), end to end over the framed
// socket: a field's check once its rules passed, not live on a submit, and
// the form's own at a field and in the summary.
func TestEngineHostFormClean(t *testing.T) {
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(hosttest.CheckManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newTestHostOf(t, hosttest.CheckBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{Manifest: p}, map[string]any{"caps": []string{"forms"}})
	ws, html := join(t, base, "/check")
	on := formHandlers(t, html)

	got := formEvent(t, ws, 2, on["submit"], "submit", map[string][]string{"email": {"taken@example.com"}, "password": {"x"}})
	contains(t, "a field's check", got, `That email address is already registered`)
	got = formEvent(t, ws, 3, on["submit"], "submit", map[string][]string{"email": {"ann@example.com"}, "password": {"ann@example.com"}})
	contains(t, "the form's check at a field", got, `Choose a password that isn&#39;t your email`)
	got = formEvent(t, ws, 4, on["submit"], "submit", map[string][]string{"email": {"ann@example.com"}, "password": {"admin"}})
	contains(t, "the form's check in the summary", got, `The word admin is no password`, `There is a problem`)
	if n := len(h.CallsOf("event")); n != 0 {
		t.Fatalf("a form the host refused called its submit %d times", n)
	}
	cs := h.CallsOf("clean")
	if len(cs) == 0 || cs[0].Event != "login.email" {
		t.Fatalf("clean calls %+v", cs)
	}
	got = formEvent(t, ws, 5, on["submit"], "submit", map[string][]string{"email": {"ann@example.com"}, "password": {"s3cret"}})
	contains(t, "a passing form", got, `<p class="count">1</p>`)
}

// A manifest with a form the host checks, from a host without the forms
// cap, fails ready.
func TestEngineHostFormCleanNeedsCap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "manifest.json")
	os.WriteFile(p, []byte(hosttest.CheckManifest), 0o600)
	h := newTestHostOf(t, hosttest.CheckBehaviors())
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Manifest: p, Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"caps": []string{"form_errors"}}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `has a form the host checks (clean), and the host didn't declare the "forms" cap`) {
		t.Fatalf("got %v", err)
	}
	<-done
}
