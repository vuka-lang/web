package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/engine"
)

// echoHost is the smallest host: one page whose state mounts as given.
type echoHost struct{}

func (echoHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	st := req.State
	if st == nil {
		st = map[string]any{}
	}
	if _, ok := st["msg"]; !ok {
		st["msg"] = "hello from the host"
	}
	return host.MountResult{State: st}, nil
}

func (echoHost) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (echoHost) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	return host.StateResult{State: req.State}, nil
}

func (echoHost) Unmount(ctx context.Context, req host.UnmountRequest) error { return nil }

func manifest(t *testing.T) []byte {
	t.Helper()
	m := map[string]any{
		"v": 0, "name": "echo",
		"routes": []any{map[string]any{"path": "/", "component": "Echo"}},
		"components": []any{map[string]any{
			"name":   "Echo",
			"state":  map[string]any{"msg": map[string]any{"kind": "string"}},
			"events": []string{},
			"ir": map[string]any{
				"s": []string{`<main><p class="msg">`, `</p></main>`},
				"d": []any{map[string]any{"t": "v", "p": []string{"msg"}, "esc": "text"}},
			},
		}},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestNewValidates(t *testing.T) {
	if _, err := engine.New(context.Background(), engine.Config{Host: echoHost{}}); err == nil || !strings.Contains(err.Error(), "manifest") {
		t.Fatalf("no manifest: %v", err)
	}
	if _, err := engine.New(context.Background(), engine.Config{Manifest: manifest(t)}); err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("no host: %v", err)
	}
}

// The engine serves the manifest's page over its Handler, in direct mode
// and over frames alike, and Close stops it.
func TestServeAndClose(t *testing.T) {
	for _, frames := range []bool{false, true} {
		e, err := engine.New(context.Background(), engine.Config{
			Manifest:        manifest(t),
			Host:            echoHost{},
			Frames:          frames,
			Log:             log.New(io.Discard, "", 0),
			ShutdownTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("frames=%v: %v", frames, err)
		}
		srv := httptest.NewServer(e.Handler())
		res, err := http.Get(srv.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(body), "hello from the host") {
			t.Fatalf("frames=%v: %d\n%s", frames, res.StatusCode, body)
		}
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := e.Close(ctx); err != nil {
			t.Fatalf("frames=%v: Close: %v", frames, err)
		}
		cancel()
		select {
		case <-e.Done():
		default:
			t.Fatalf("frames=%v: Done isn't closed after Close", frames)
		}
	}
}

// ctxHost proves the in-process contract: a request's context values
// reach the host's calls — through the call-timeout wrapper too.
type ctxHost struct{ echoHost }

type tenantKey struct{}

func (ctxHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	v, _ := ctx.Value(tenantKey{}).(string)
	return host.MountResult{State: map[string]any{"msg": "tenant=" + v}}, nil
}

func TestDirectCallsCarryContextValues(t *testing.T) {
	e, err := engine.New(context.Background(), engine.Config{
		Manifest: manifest(t), Host: ctxHost{}, Log: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.Handler().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tenantKey{}, "acme")))
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), "tenant=acme") {
		t.Fatalf("the middleware's value doesn't reach Mount:\n%s", body)
	}
}

// OpenUpload is read_upload without the copy: an entry nobody was given is
// gone, with the call's own code.
func TestOpenUploadRefusesAnEntryNobodyWasGiven(t *testing.T) {
	e, err := engine.New(context.Background(), engine.Config{
		Manifest: manifest(t), Host: echoHost{}, Log: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	_, err = e.OpenUpload("up_nothing")
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "gone" {
		t.Fatalf("OpenUpload of no entry: %v", err)
	}
}
