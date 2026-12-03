package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
)

// obsSection is [server] as a host SDK declares it with health and
// metrics (#227).
var obsSection = map[string]any{
	"section": "server",
	"fields":  map[string]any{"addr": "string", "workers": "int", "health": "any", "metrics": "any"},
	"from":    "the vuka SDK",
}

// [server] health and metrics, from vuka.toml and SERVER_*, move the
// health endpoint and serve the metrics; a value that can't be served
// fails ready, naming where it was set.
func TestServerHealthMetrics(t *testing.T) {
	addr := freeAddr(t)
	toml := "[server]\naddr = \"" + addr + "\"\nhealth = \"/up\"\n"
	e := startConfigEngine(t, toml, []any{obsSection}, nil, "SERVER_METRICS=/internal/metrics", "PORT=")
	if e.readyErr != nil {
		t.Fatal(e.readyErr)
	}
	defer e.stop(t)
	base := "http://" + addr
	if res, body := getHeaders(t, base+"/up"); res.StatusCode != 200 || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("/up: %d %s", res.StatusCode, body)
	}
	if res, _ := getHeaders(t, base+"/healthz"); res.StatusCode != 404 {
		t.Fatalf("/healthz once moved: %d", res.StatusCode)
	}
	getHeaders(t, base+"/")
	res, body := getHeaders(t, base+"/internal/metrics")
	if res.StatusCode != 200 || !strings.Contains(string(body), `vuka_http_requests_total{route="/",method="GET",code="200"} 1`) {
		t.Fatalf("metrics: %d %s", res.StatusCode, body)
	}

	for _, tc := range []struct{ toml, env, want string }{
		{"[server]\nmetrics = \"metrics\"\n", "", `server.metrics (FILE:2): "metrics" is neither a path nor an address`},
		{"", "SERVER_HEALTH=/_vuka/up", `server.health (SERVER_HEALTH): "/_vuka/up" is under the engine's /_vuka/`},
		{"[server]\nhealth = 3\n", "", `server.health (FILE:2): a path`},
	} {
		env := []string{"PORT="}
		if tc.env != "" {
			env = append(env, tc.env)
		}
		e := startConfigEngine(t, tc.toml, []any{obsSection}, nil, env...)
		var he *host.Error
		if !errors.As(e.readyErr, &he) || he.Code != "ready_failed" {
			t.Fatalf("ready: %v", e.readyErr)
		}
		if want := strings.ReplaceAll(tc.want, "FILE", filepath.Join(e.cmd.Dir, "vuka.toml")); !strings.Contains(he.Message, want) {
			t.Fatalf("%s\nwant %s", he.Message, want)
		}
		if code := e.wait(t); code != 1 {
			t.Fatalf("exit status %d", code)
		}
	}
}
