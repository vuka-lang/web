package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// paySection is a host app's [pay], as an SDK declares it.
var paySection = map[string]any{
	"section":  "pay",
	"fields":   map[string]any{"retries": "int", "timeout": "duration", "currency": "string", "hosts": "[]string", "smtp.port": "int"},
	"defaults": map[string]any{"retries": 3, "timeout": "30s", "currency": "USD"},
	"from":     "app.py:4",
}

var serverSection = map[string]any{
	"section": "server",
	"fields":  map[string]any{"addr": "string", "workers": "int"},
	"from":    "the vuka SDK",
}

// configEngine is a running engine for a host app in project (its
// vuka.toml written from toml), the manifest declaring sections: the
// host's connection, and ready's reply or error.
type configEngine struct {
	hc     *hostproto.Conn
	cmd    *exec.Cmd
	stdout bytes.Buffer
	exited chan error
	ready  struct {
		Addr   string
		Caps   []string
		Config map[string]any
	}
	readyErr error
}

func startConfigEngine(t *testing.T, toml string, sections []any, args []string, env ...string) *configEngine {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkcfg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	project := filepath.Join(dir, "project")
	os.Mkdir(project, 0o755)
	var raw map[string]any
	if err := json.Unmarshal([]byte(hosttest.AppManifest), &raw); err != nil {
		t.Fatal(err)
	}
	raw["config"] = sections
	if toml != "" {
		file := filepath.Join(project, "vuka.toml")
		if err := os.WriteFile(file, []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
		raw["config_file"] = file
	}
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	e := &configEngine{exited: make(chan error, 1)}
	e.cmd = engineCmd(t, append([]string{"--host-sock", sock}, args...)...)
	e.cmd.Dir = project
	e.cmd.Stdout = &e.stdout
	e.cmd.Env = append(e.cmd.Env, env...)
	if err := e.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { e.exited <- e.cmd.Wait() }()
	t.Cleanup(func() { e.cmd.Process.Kill() })
	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	e.hc = hostproto.New(nc, hostproto.Serve(hosttest.NewFake(hosttest.Behaviors())))
	t.Cleanup(func() { e.hc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.readyErr = e.hc.Call(ctx, "ready", map[string]any{"manifest": raw, "caps": []string{"config"}}, &e.ready)
	return e
}

func (e *configEngine) stop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.hc.Call(ctx, "stop", nil, nil)
	e.wait(t)
}

func (e *configEngine) wait(t *testing.T) int {
	t.Helper()
	select {
	case err := <-e.exited:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	case <-time.After(15 * time.Second):
		t.Fatal("the engine didn't exit")
	}
	return -1
}

// Each key resolves on its own: the environment beats the --config file,
// which beats the project's vuka.toml, which beats the declared default.
// ready's reply carries the values; a duration in seconds, a sub-table
// nested. The engine listens on [server] addr without --addr.
func TestConfigLayers(t *testing.T) {
	addr := freeAddr(t)
	ops := filepath.Join(t.TempDir(), "ops.toml")
	os.WriteFile(ops, []byte("[pay]\ntimeout = \"2m\"\ncurrency = \"GBP\"\n"), 0o644)
	e := startConfigEngine(t, "[server]\naddr = \""+addr+"\"\n[pay]\nretries = 5\ncurrency = \"EUR\"\nhosts = [\"a\", \"b\"]\n[pay.smtp]\nport = 25\n",
		[]any{paySection, serverSection}, []string{"--config", ops}, "PAY_CURRENCY=TZS", "PORT=")
	if e.readyErr != nil {
		t.Fatal(e.readyErr)
	}
	defer e.stop(t)
	want := map[string]any{
		"pay": map[string]any{
			"retries":  5.0,   // the project's file
			"timeout":  120.0, // --config, in seconds
			"currency": "TZS", // the environment
			"hosts":    []any{"a", "b"},
			"smtp":     map[string]any{"port": 25.0},
		},
		"server": map[string]any{"addr": addr, "workers": 0.0},
	}
	if !reflect.DeepEqual(e.ready.Config, want) {
		t.Fatalf("config %v\nwant %v", e.ready.Config, want)
	}
	if e.ready.Addr != addr || !strings.Contains(strings.Join(e.ready.Caps, ","), "config") {
		t.Fatalf("ready %+v", e.ready)
	}
	// the config call: one key, converted to a kind, with its layer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r struct {
		Value any
		Layer string
		From  string
	}
	if err := e.hc.Call(ctx, "config", map[string]any{"key": "pay.timeout", "kind": "duration"}, &r); err != nil || r.Value != 120.0 || r.Layer != "--config" || r.From != ops+":2" {
		t.Fatalf("config pay.timeout: %+v %v", r, err)
	}
	r.Value, r.Layer = nil, ""
	if err := e.hc.Call(ctx, "config", map[string]any{"key": "feature.beta", "kind": "bool"}, &r); err != nil || r.Value != nil || r.Layer != "" {
		t.Fatalf("an unset key: %+v %v", r, err)
	}
	err := e.hc.Call(ctx, "config", map[string]any{"key": "pay.currency", "kind": "int"}, &r)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "bad_value" || he.Message != "config: environment variable PAY_CURRENCY (pay.currency): not a valid int64" {
		t.Fatalf("a value that doesn't convert: %v", err)
	}
}

// A key of a declared table no field takes, and a value that doesn't
// convert, fail ready with web/config's messages: the file and line, the
// nearest key, where the table was declared.
func TestConfigErrors(t *testing.T) {
	e := startConfigEngine(t, "[pay]\nretrys = 4\ntimeout = \"soon\"\n", []any{paySection}, nil)
	var he *host.Error
	if !errors.As(e.readyErr, &he) || he.Code != "ready_failed" {
		t.Fatalf("ready: %v", e.readyErr)
	}
	file := filepath.Join(e.cmd.Dir, "vuka.toml")
	for _, want := range []string{
		file + `:3: pay.timeout: not a duration: write it like "30s" or "1h30m"`,
		file + `:2: unknown key retrys in [pay]: did you mean retries? its keys are currency, hosts, retries, smtp.port, timeout (declared by Section at app.py:4)`,
	} {
		if !strings.Contains(he.Message, want) {
			t.Errorf("%s\nwant %s", he.Message, want)
		}
	}
	if code := e.wait(t); code != 1 {
		t.Fatalf("exit status %d", code)
	}
}

// A bad environment value names the variable, never the value.
func TestConfigEnvError(t *testing.T) {
	e := startConfigEngine(t, "", []any{paySection}, nil, "PAY_TIMEOUT=soon")
	var he *host.Error
	if !errors.As(e.readyErr, &he) || he.Message != `config: environment variable PAY_TIMEOUT (pay.timeout): not a duration: write it like "30s" or "1h30m"` {
		t.Fatalf("ready: %v", e.readyErr)
	}
}

// [db] is the Go build's: a host app's file setting it fails ready.
func TestConfigRefusesDB(t *testing.T) {
	e := startConfigEngine(t, "[db]\ndialects = [\"sqlite\"]\n", []any{paySection}, nil)
	var he *host.Error
	if !errors.As(e.readyErr, &he) || !strings.Contains(he.Message, "vuka.toml:2: [db] is the Go build's") {
		t.Fatalf("ready: %v", e.readyErr)
	}
}

// A host whose manifest declares a db section owns [db]: the file's
// values resolve like any app section's.
func TestConfigDeclaredDB(t *testing.T) {
	db := map[string]any{
		"section":  "db",
		"fields":   map[string]any{"url": "string", "pool": "int"},
		"defaults": map[string]any{"pool": 5},
		"from":     "app.py:2",
	}
	e := startConfigEngine(t, "[db]\nurl = \"sqlite:///app.db\"\n", []any{db}, nil, "PORT=")
	if e.readyErr != nil {
		t.Fatal(e.readyErr)
	}
	defer e.stop(t)
	want := map[string]any{"db": map[string]any{"url": "sqlite:///app.db", "pool": 5.0}}
	if !reflect.DeepEqual(e.ready.Config, want) {
		t.Fatalf("config %v\nwant %v", e.ready.Config, want)
	}
}

// --config-dump prints every key, its value, layer and source, then exits
// without serving.
func TestConfigDump(t *testing.T) {
	e := startConfigEngine(t, "[pay]\nretries = 5\n[stripe]\napi_key = \"s3cret\"\n", []any{paySection}, []string{"--config-dump"}, "PAY_CURRENCY=TZS")
	if e.readyErr == nil {
		t.Fatal("ready answered: the dump exits before serving")
	}
	if code := e.wait(t); code != 0 {
		t.Fatalf("exit status %d", code)
	}
	out := e.stdout.String()
	file := filepath.Join(e.cmd.Dir, "vuka.toml")
	for _, want := range []string{
		"# embedded: " + file,
		"KEY", "LAYER", "FROM",
		"pay.currency", `"TZS"`, "PAY_CURRENCY",
		"pay.retries", file + ":2",
		"pay.timeout", `"30s"`, "default", "[pay] at app.py:4",
		"******",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "s3cret") {
		t.Errorf("a secret shown:\n%s", out)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}
