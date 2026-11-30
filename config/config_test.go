package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// sandbox gives a test a working directory (cwd), a directory the binary
// is in (bin), and a fresh config; env vars an env file sets are unset
// after it.
func sandbox(t *testing.T, files map[string]string) (cwd, bin string) {
	t.Helper()
	reset()
	cwd, bin = t.TempDir(), t.TempDir()
	for name, src := range files {
		dir := cwd
		if after, ok := strings.CutPrefix(name, "bin/"); ok {
			dir, name = bin, after
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(cwd, "go.mod"), []byte("module example.com/shop\n"), 0o644)
	t.Chdir(cwd)
	old := executable
	executable = func() (string, error) { return filepath.Join(bin, "shop"), nil }
	t.Cleanup(func() {
		executable = old
		st.Lock()
		set := st.envSet
		st.Unlock()
		for k := range set {
			os.Unsetenv(k)
		}
		reset()
	})
	return cwd, bin
}

func lookup(t *testing.T, key string) Value {
	t.Helper()
	v, ok := Lookup(key)
	if !ok {
		t.Fatalf("%s: not set", key)
	}
	return v
}

// Every layer beats every one below it, key by key: a is set by all six,
// b by the five below the environment, and so on down to f, which only
// the declared default has.
func TestLayerPrecedence(t *testing.T) {
	sandbox(t, map[string]string{
		"ops.toml":      "[shop]\na = \"explicit\"\nb = \"explicit\"\nc = \"explicit\"\n",
		"bin/vuka.toml": "[shop]\na = \"beside\"\nb = \"beside\"\nc = \"beside\"\nd = \"beside\"\n",
		"shop.env":      "SHOP_A=dotenv\nSHOP_B=dotenv\n",
		"bin/.env":      "SHOP_C=beside-dotenv\n",
	})
	Embed([]byte("dotenv = [\"shop.env\"]\n[shop]\na = \"embedded\"\nb = \"embedded\"\nc = \"embedded\"\nd = \"embedded\"\ne = \"embedded\"\n"))
	st.explicit = "ops.toml"
	for _, k := range []string{"a", "b", "c", "d", "e", "f"} {
		Declare("shop."+k, "default")
	}
	t.Setenv("SHOP_A", "env")
	want := []struct {
		key   string
		val   string
		layer Layer
	}{
		{"shop.a", "env", Env},
		{"shop.b", "dotenv", DotEnv},
		{"shop.c", "beside-dotenv", DotEnv},
		{"shop.d", "beside", Beside},
		{"shop.e", "embedded", Embedded},
		{"shop.f", "default", Default},
	}
	for _, w := range want {
		if v := lookup(t, w.key); v.Value != w.val || v.Layer != w.layer {
			t.Errorf("%s = %v from %s; want %q from %s", w.key, v.Value, v.Layer, w.val, w.layer)
		}
	}
	// the explicit file, under the env and env-file layers
	t.Setenv("SHOP_B", "")
	os.Unsetenv("SHOP_B")
	os.Unsetenv("SHOP_C")
	if v := lookup(t, "shop.b"); v.Value != "explicit" || v.Layer != Explicit || v.Source != "ops.toml:3" {
		t.Errorf("shop.b without env = %+v", v)
	}
	if v := lookup(t, "shop.c"); v.Value != "explicit" || v.Layer != Explicit {
		t.Errorf("shop.c without env = %+v", v)
	}
	if err := Boot(); err != nil {
		t.Fatal(err)
	}
}

func TestExplicitFromEnv(t *testing.T) {
	sandbox(t, map[string]string{"ops.toml": "[server]\naddr = \":9000\"\n"})
	Embed([]byte("[server]\naddr = \":8080\"\n"))
	t.Setenv(ExplicitEnv, "ops.toml")
	if v := lookup(t, "server.addr"); v.Value != ":9000" || v.Layer != Explicit {
		t.Errorf("VUKA_CONFIG: %+v", v)
	}
}

func TestMissingExplicitFile(t *testing.T) {
	sandbox(t, nil)
	st.explicit = "nope.toml"
	if err := Boot(); err == nil || !strings.Contains(err.Error(), "nope.toml") {
		t.Errorf("Boot: %v", err)
	}
}

func TestDotEnvNeverBeatsRealEnv(t *testing.T) {
	sandbox(t, map[string]string{"shop.env": "SHOP_KEY=from-file\nSHOP_ONLY=from-file\n"})
	Embed([]byte("dotenv = [\"shop.env\"]\n"))
	t.Setenv("SHOP_KEY", "real")
	if v := lookup(t, "shop.key"); v.Value != "real" || v.Layer != Env {
		t.Errorf("shop.key = %+v", v)
	}
	if os.Getenv("SHOP_KEY") != "real" {
		t.Errorf("the env file overwrote the real environment")
	}
	if v := lookup(t, "shop.only"); v.Value != "from-file" || v.Layer != DotEnv || !strings.Contains(v.Source, "shop.env") {
		t.Errorf("shop.only = %+v", v)
	}
}

func TestDotEnvExpandsFiles(t *testing.T) {
	sandbox(t, map[string]string{".secrets": "SHOP_DB_PASSWORD=hunter2\n"})
	Embed([]byte("dotenv = [\".secrets\"]\n[db]\npassword = \"${SHOP_DB_PASSWORD}\"\nuser = \"${SHOP_DB_USER:-app}\"\nhost = \"${SHOP_DB_HOST}\"\n"))
	Declare("db.host", "localhost")
	if got := Get[string]("db.password"); got != "hunter2" {
		t.Errorf("db.password = %q", got)
	}
	if got := Get[string]("db.user"); got != "app" {
		t.Errorf("db.user = %q", got)
	}
	// an unset variable leaves the key to the layers below
	if v := lookup(t, "db.host"); v.Value != "localhost" || v.Layer != Default {
		t.Errorf("db.host = %+v", v)
	}
}

func TestRequiredDotEnv(t *testing.T) {
	sandbox(t, nil)
	Embed([]byte("dotenv = [\".env\", \"!secrets.env\"]\n"))
	err := Boot()
	if err == nil || !strings.Contains(err.Error(), "secrets.env") || !strings.Contains(err.Error(), "must exist") {
		t.Fatalf("Boot: %v", err)
	}
	if strings.Contains(err.Error(), "\".env\"") || strings.Contains(err.Error(), "names .env,") {
		t.Errorf("an optional file reported missing: %v", err)
	}
}

func TestBuildTimeWarning(t *testing.T) {
	sandbox(t, map[string]string{"bin/vuka.toml": "[ui]\ntheme = \"dark\"\n[server]\naddr = \":9000\"\n", "ops.toml": "[compile]\nimplicit_ctx = false\n"})
	st.explicit = "ops.toml"
	BuildTime("db.models")
	Embed([]byte("[ui]\ntheme = \"light\"\n[db]\nmodels = \"x\"\n"))
	w := strings.Join(Warnings(), "\n")
	for _, want := range []string{"vuka.toml:2 sets ui.theme", "ops.toml:2 sets compile.implicit_ctx"} {
		if !strings.Contains(w, want) {
			t.Errorf("no warning %q in\n%s", want, w)
		}
	}
	if strings.Contains(w, "server.addr") || strings.Contains(w, "db.models") {
		t.Errorf("a runtime key, or an embedded build-time key, warned:\n%s", w)
	}
	var b bytes.Buffer
	Dump(&b)
	if !strings.Contains(b.String(), "no effect at run time") {
		t.Errorf("the dump doesn't mark the override:\n%s", b.String())
	}
	if !strings.Contains(w, "rebuild") {
		t.Errorf("the warning doesn't say what to do:\n%s", w)
	}
}

func TestDumpAttribution(t *testing.T) {
	sandbox(t, map[string]string{"bin/vuka.toml": "[server]\naddr = \":9000\"\n"})
	Declare("server.timeout", 30*time.Second)
	t.Setenv("SERVER_NAME", "orders")
	type Pay struct {
		Retries int
		Cards   map[string]string
	}
	Section("pay", Pay{Retries: 3})
	Embed([]byte("[server]\naddr = \":8080\"\nname = \"shop\"\n[db]\npassword = \"s3cret\"\n[pay.cards]\nvisa = \"on\"\n"))
	var b bytes.Buffer
	if err := Dump(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, line := range []string{
		`server.addr     ":9000"     beside binary`,
		`server.name     "orders"    env`,
		`server.timeout  "30s"       default`,
		`db.password     ******      embedded`,
		`pay.retries     3           default`,
		`pay.cards.visa  "on"        embedded`,
	} {
		if !strings.Contains(strings.Join(strings.Fields(out), " "), strings.Join(strings.Fields(line), " ")) {
			t.Errorf("no line %q in\n%s", line, out)
		}
	}
	if strings.Contains(out, "s3cret") {
		t.Error("the dump shows a secret")
	}
	if !strings.Contains(out, "SERVER_NAME") || !strings.Contains(out, "vuka.toml:2") {
		t.Errorf("the dump doesn't name the sources:\n%s", out)
	}
}

func TestGet(t *testing.T) {
	sandbox(t, nil)
	Embed([]byte("[db]\nport = 5433\nhosts = [\"a\", \"b\"]\ntimeout = \"5s\"\n[server]\nport = \"${SHOP_PORT}\"\n"))
	if got := Get[int]("db.port"); got != 5433 {
		t.Errorf("db.port = %d", got)
	}
	if got := Get("db.port", 1); got != 5433 {
		t.Errorf("db.port with a default = %d", got)
	}
	if got := Get("db.missing", 42); got != 42 {
		t.Errorf("a default: %d", got)
	}
	if got := Get[int]("db.missing"); got != 0 {
		t.Errorf("no default: %d", got)
	}
	if got := Get[[]string]("db.hosts"); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("db.hosts = %v", got)
	}
	if got := Get[time.Duration]("db.timeout"); got != 5*time.Second {
		t.Errorf("db.timeout = %v", got)
	}
	t.Setenv("DB_PORT", "6000")
	t.Setenv("SHOP_PORT", "7000")
	if got := Get[int]("db.port"); got != 6000 {
		t.Errorf("DB_PORT: %d", got)
	}
	if got := Get[int]("server.port"); got != 7000 {
		t.Errorf("a ${VAR} string as an int: %d", got)
	}
	Declare("db.pool", 10)
	if got := Get[int64]("db.pool", 99); got != 10 {
		t.Errorf("a declared default wins over Get's: %d", got)
	}
	t.Setenv("DB_PORT", "many")
	if got := Get("db.port", 1); got != 1 {
		t.Errorf("a bad value gives the default: %d", got)
	}
	if err := Boot(); err == nil || !strings.Contains(err.Error(), "DB_PORT") || strings.Contains(err.Error(), "many") {
		t.Errorf("Boot names the variable, not the value: %v", err)
	}
}

type payConfig struct {
	Retries  int
	Timeout  time.Duration
	Currency string `toml:"currency"`
	Internal string `toml:"-"`
	Card     struct {
		Brand string
		Limit int64 `toml:"max_limit"`
	}
}

func TestSection(t *testing.T) {
	sandbox(t, map[string]string{"bin/vuka.toml": "[pay]\ntimeout = \"45s\"\n"})
	pay := Section("pay", payConfig{Retries: 3, Timeout: 30 * time.Second, Currency: "EUR"})
	Embed([]byte("[pay]\nretries = 5\ntimeout = \"10s\"\n[pay.card]\nbrand = \"visa\"\nmax_limit = 500\n"))
	t.Setenv("PAY_CURRENCY", "USD")
	if err := Boot(); err != nil {
		t.Fatal(err)
	}
	got := pay.Get()
	if got.Retries != 5 || got.Timeout != 45*time.Second || got.Currency != "USD" || got.Card.Brand != "visa" || got.Card.Limit != 500 {
		t.Errorf("pay = %+v", got)
	}
	if Get[string]("pay.currency") != "USD" || Get[int]("pay.retries") != 5 {
		t.Error("Get doesn't see what the section sees")
	}
	if v := lookup(t, "pay.currency"); v.Layer != Env {
		t.Errorf("pay.currency from %s", v.Layer)
	}
}

func TestSectionDefaults(t *testing.T) {
	sandbox(t, nil)
	pay := Section("pay", payConfig{Retries: 3})
	if got := pay.Get(); got.Retries != 3 || got.Timeout != 0 {
		t.Errorf("pay = %+v", got)
	}
	if v := lookup(t, "pay.retries"); v.Value != 3 || v.Layer != Default {
		t.Errorf("pay.retries = %+v", v)
	}
}

func TestSectionStrict(t *testing.T) {
	sandbox(t, map[string]string{"bin/vuka.toml": "[pay]\nretires = 5\n\n[pay.card]\ncolour = \"red\"\n"})
	pay := Section("pay", payConfig{})
	err := Boot()
	if err == nil {
		t.Fatal("unknown keys decoded")
	}
	msg := err.Error()
	for _, want := range []string{"vuka.toml:2: unknown key retires in [pay]: did you mean retries?", "vuka.toml:5: unknown key card.colour in [pay]"} {
		if !strings.Contains(msg, want) {
			t.Errorf("no %q in\n%s", want, msg)
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("Get of a table that doesn't decode didn't panic")
		}
	}()
	pay.Get()
}

func TestSectionBadValue(t *testing.T) {
	sandbox(t, nil)
	Section("pay", payConfig{})
	Embed([]byte("[pay]\nretries = \"three\"\ntimeout = 30\n"))
	err := Boot()
	if err == nil || !strings.Contains(err.Error(), "vuka.toml (embedded):2: pay.retries") || !strings.Contains(err.Error(), `"30s"`) {
		t.Errorf("Boot: %v", err)
	}
}

func TestSectionDuplicateOwner(t *testing.T) {
	sandbox(t, nil)
	Section("pay", payConfig{})
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(r.(string), "[pay] has two owners") {
			t.Errorf("recover: %v", r)
		}
	}()
	Section("pay", payConfig{})
}

func TestSectionMap(t *testing.T) {
	sandbox(t, nil)
	type limit struct{ Max int }
	feeds := Section("feeds", map[string]limit{"news": {Max: 5}})
	Embed([]byte("[feeds.news]\nmax = 10\n[feeds.sport]\nmax = 3\n"))
	t.Setenv("FEEDS_SPORT_MAX", "4")
	if err := Boot(); err != nil {
		t.Fatal(err)
	}
	if got := feeds.Get(); got["news"].Max != 10 || got["sport"].Max != 4 {
		t.Errorf("feeds = %+v", got)
	}
}

func TestSectionOfBuildTimeTable(t *testing.T) {
	sandbox(t, nil)
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "vuka build") {
			t.Errorf("recover: %v", r)
		}
	}()
	Section("ui", payConfig{})
}

func TestTakeArgs(t *testing.T) {
	reset()
	defer reset()
	got := takeArgs([]string{"app", "-v", "--config", "ops.toml", "--config-dump", "serve", "--", "--config", "x"})
	if !reflect.DeepEqual(got, []string{"app", "-v", "serve", "--", "--config", "x"}) || st.explicit != "ops.toml" || !st.dump {
		t.Errorf("takeArgs = %v, explicit %q, dump %v", got, st.explicit, st.dump)
	}
	if got := takeArgs([]string{"app", "-config=a.toml", "config"}); !reflect.DeepEqual(got, []string{"app", "config"}) || st.explicit != "a.toml" {
		t.Errorf("takeArgs = %v, explicit %q", got, st.explicit)
	}
}

func TestParseTOML(t *testing.T) {
	src := `# settings
top = 1
[server]
addr = ":8080" # a comment
"quoted key" = 'literal\n'
tls.cert = """
multi
line"""
ports = [
  80,
  443, # trailing
]
ratio = 1_000.5
on = true
limits = { max = 3, inner = { deep = "x" } }
when = 1979-05-27 07:32:00
`
	got, err := parseTOML("vuka.toml", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"top": int64(1), "server.addr": ":8080", "server.quoted key": `literal\n`, "server.tls.cert": "multi\nline",
		"server.ports": []any{int64(80), int64(443)}, "server.ratio": 1000.5, "server.on": true,
		"server.limits.max": int64(3), "server.limits.inner.deep": "x", "server.when": "1979-05-27 07:32:00",
	}
	for k, w := range want {
		if e, ok := got[k]; !ok || !reflect.DeepEqual(e.val, w) {
			t.Errorf("%s = %#v, want %#v", k, e.val, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("keys: %v", sortedKeys(got))
	}
	if got["server.ports"].line != 9 {
		t.Errorf("ports at line %d", got["server.ports"].line)
	}
	for _, bad := range []string{"[[items]]\n", "a = \n", "a = 1\na = 2\n", "a = hello\n", "[x\n", "a = \"open\n"} {
		if _, err := parseTOML("f.toml", []byte(bad)); err == nil || !strings.HasPrefix(err.Error(), "f.toml:") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestSnake(t *testing.T) {
	for in, want := range map[string]string{"Retries": "retries", "RetryCount": "retry_count", "APIKey": "api_key", "MaxIdleConns": "max_idle_conns", "ID": "id"} {
		if got := snake(in); got != want {
			t.Errorf("snake(%s) = %s, want %s", in, got, want)
		}
	}
}

// Without an embedded copy (vuka run, plain go build) the module's own
// vuka.toml is the base, also when the binary sits beside it.
func TestModuleFileWithoutEmbed(t *testing.T) {
	cwd, _ := sandbox(t, map[string]string{"vuka.toml": "[ui]\ntheme = \"dark\"\n[server]\naddr = \":8080\"\n"})
	executable = func() (string, error) { return filepath.Join(cwd, "shop"), nil }
	if v := lookup(t, "server.addr"); v.Layer != Embedded || !strings.HasSuffix(v.Source, "vuka.toml:4") {
		t.Errorf("server.addr = %+v", v)
	}
	if w := Warnings(); len(w) != 0 {
		t.Errorf("the module's own file warned: %v", w)
	}
}
