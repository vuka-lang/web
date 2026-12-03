package config

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	tInt      = reflect.TypeFor[int64]()
	tString   = reflect.TypeFor[string]()
	tDuration = reflect.TypeFor[time.Duration]()
)

// A project file is the base layer; nothing beside the binary is read, and
// the layers above it still win key by key.
func TestProjectLayers(t *testing.T) {
	cwd, _ := sandbox(t, map[string]string{
		"bin/vuka.toml": "[pay]\nretries = 99\n",
		"bin/.env":      "PAY_CURRENCY=beside\n",
		"project.toml":  "[pay]\nretries = 5\ntimeout = \"1m\"\ncurrency = \"EUR\"\n",
		"ops.toml":      "[pay]\ntimeout = \"2m\"\n",
	})
	Project(filepath.Join(cwd, "project.toml"))
	st.explicit = "ops.toml"
	t.Setenv("PAY_CURRENCY", "TZS")
	tab, err := DeclareTable("pay", []Field{{"retries", tInt}, {"timeout", tDuration}, {"currency", tString}, {"region", tString}},
		map[string]any{"retries": 3.0, "timeout": "30s", "region": "eu"}, "app.py:4")
	if err != nil {
		t.Fatal(err)
	}
	if err := Boot(); err != nil {
		t.Fatal(err)
	}
	got, err := tab.Values()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"retries": int64(5), "timeout": 2 * time.Minute, "currency": "TZS", "region": "eu"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	if v := lookup(t, "pay.retries"); v.Layer != Embedded || !strings.HasSuffix(v.Source, "project.toml:2") {
		t.Fatalf("%+v", v)
	}
	if v := lookup(t, "pay.region"); v.Layer != Default || v.Source != "[pay] at app.py:4" {
		t.Fatalf("%+v", v)
	}
}

// Sub-tables are dotted keys; maps take any keys of their table.
func TestDeclareTableNested(t *testing.T) {
	cwd, _ := sandbox(t, map[string]string{"vuka.toml": "[mail]\nfrom = \"a@b\"\n[mail.smtp]\nhost = \"h\"\nport = 25\n[mail.limits]\nx = 1\ny = 2\n"})
	Project(filepath.Join(cwd, "vuka.toml"))
	tab, err := DeclareTable("mail", []Field{{"from", tString}, {"smtp.host", tString}, {"smtp.port", tInt}, {"limits", reflect.TypeFor[map[string]int64]()}, {"to", reflect.TypeFor[[]string]()}},
		map[string]any{"to": []any{"ops"}}, "mail.py:1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := tab.Values()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"from": "a@b", "smtp.host": "h", "smtp.port": int64(25), "limits": map[string]int64{"x": 1, "y": 2}, "to": []string{"ops"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// Unknown keys and bad values are Section's errors, word for word.
func TestDeclareTableErrors(t *testing.T) {
	cwd, _ := sandbox(t, map[string]string{"vuka.toml": "[pay]\nretrys = 4\ntimeout = \"soon\"\n"})
	Project(filepath.Join(cwd, "vuka.toml"))
	if _, err := DeclareTable("pay", []Field{{"retries", tInt}, {"timeout", tDuration}}, nil, "app.py:4"); err != nil {
		t.Fatal(err)
	}
	err := Boot()
	file := filepath.Join(cwd, "vuka.toml")
	for _, want := range []string{
		file + `:3: pay.timeout: not a duration: write it like "30s" or "1h30m"`,
		file + `:2: unknown key retrys in [pay]: did you mean retries? its keys are retries, timeout (declared by Section at app.py:4)`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v\nwant %s", err, want)
		}
	}
	for _, tc := range []struct {
		name   string
		fields []Field
		defs   map[string]any
		want   string
	}{
		{"pay", nil, nil, "[pay] has two owners"},
		{"fmt", nil, nil, "[fmt] is read by vuka build"},
		{"bad name", nil, nil, "a table's name is a dotted key"},
		{"x", []Field{{"a", tInt}, {"a.b", tInt}}, nil, "key a.b is under a, which is a key"},
		{"x", []Field{{"a.b", tInt}, {"a", tInt}}, nil, "key a is a table of other keys too"},
		{"x", []Field{{"a", tDuration}}, map[string]any{"a": 30.0}, `config: the default of x.a ([x] at here:1): a duration is a string: "30s", "5m"`},
		{"x", []Field{{"a", tInt}}, map[string]any{"b": 1.0}, "a default for b, which isn't one of its keys"},
	} {
		_, err := DeclareTable(tc.name, tc.fields, tc.defs, "here:1")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %v: %v, want %q", tc.name, tc.fields, err, tc.want)
		}
	}
}

// GetAs converts as Get does, and the dump lists what it asked.
func TestGetAsAndFileKeys(t *testing.T) {
	cwd, _ := sandbox(t, map[string]string{"vuka.toml": "[feature]\nbeta = true\nwait = \"x\"\n[db]\ndialects = [\"sqlite\"]\n"})
	Project(filepath.Join(cwd, "vuka.toml"))
	if v, ok, err := GetAs("feature.beta", reflect.TypeFor[bool]()); err != nil || !ok || v != true {
		t.Fatal(v, ok, err)
	}
	if _, ok, err := GetAs("feature.wait", tDuration); !ok || err == nil || !strings.Contains(err.Error(), "vuka.toml:3: feature.wait: not a duration") {
		t.Fatal(ok, err)
	}
	if _, ok, err := GetAs("feature.nope", tInt); ok || err != nil {
		t.Fatal(ok, err)
	}
	t.Setenv("FEATURE_NOPE", "7")
	if v, _, _ := GetAs("feature.nope", tInt); v != int64(7) {
		t.Fatal(v)
	}
	keys := FileKeys()
	if len(keys) != 3 || keys[0].Key != "db.dialects" || keys[0].Layer != Embedded || !strings.HasSuffix(keys[0].Source, "vuka.toml:5") {
		t.Fatalf("%+v", keys)
	}
	var b bytes.Buffer
	Dump(&b)
	if !strings.Contains(b.String(), "feature.nope") {
		t.Fatal(b.String())
	}
}
