package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/config"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The app's configuration (vuka-lang/python#34): a host app's vuka.toml
// tables, declared in its manifest ("config", "config_file") and resolved
// here by web/config through the six layers a Go app's are — the
// environment, env files, --config / VUKA_CONFIG, and the project's file,
// over the declared defaults. One implementation of the precedence rules:
// the host gets the values in ready's reply and never reads a file itself.

// hosted reports whether the app reads configuration: its manifest
// declares sections or names a project file, or the host takes the config
// cap. A manifest without any (a host predating it) keeps the engine's
// config as it was.
func hosted(m *host.Manifest, caps hostproto.Caps) bool {
	return caps.Config || len(m.Config) > 0 || m.ConfigFile != ""
}

// resolveConfig declares m's sections and resolves every layer, as a Go
// app's Build does (config.Boot): with --config-dump the engine prints the
// effective config and exits here. The result is each section's values,
// by section and field (a sub-table's fields nested), as JSON values: a
// duration as a number of seconds. Errors are web/config's own, each with
// the file and line (or the variable) and the nearest key.
func resolveConfig(m *host.Manifest) (map[string]any, error) {
	config.Project(m.ConfigFile)
	if err := goOnlyTables(m); err != nil {
		return nil, err
	}
	tables := make([]*config.Table, len(m.Config))
	var errs []error
	for i, s := range m.Config {
		fields := make([]config.Field, 0, len(s.Fields))
		for _, k := range sortedKeys(s.Fields) {
			fields = append(fields, config.Field{Key: k, Type: kindType(s.Fields[k])})
		}
		from := s.From
		if from == "" {
			from = "the host's manifest"
		}
		t, err := config.DeclareTable(s.Section, fields, s.Defaults, from)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		tables[i] = t
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if err := config.Boot(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for i, s := range m.Config {
		vals, err := tables[i].Values()
		if err != nil {
			return nil, err
		}
		sec := map[string]any{}
		for k, v := range vals {
			setDotted(sec, k, jsonValue(v))
		}
		out[s.Section] = sec
	}
	return out, nil
}

// goOnlyTables refuses [db] in a host app's files: the Go build links the
// orm's dialects and migrations from it, which a host app has no use for.
// Silently ignored, the table would read as if it did something. A host
// declaring a db section of its own (its database's url, which it opens
// and the engine's reads run against, reads.go) owns the table (#207).
func goOnlyTables(m *host.Manifest) error {
	if slices.ContainsFunc(m.Config, func(s host.ConfigSection) bool { return s.Section == host.DBSection }) {
		return nil
	}
	for _, v := range config.FileKeys() {
		if v.Key == "db" || strings.HasPrefix(v.Key, "db.") {
			return fmt.Errorf("%s: [db] is the Go build's (the orm's dialects and migrations it links): a host app opens its database itself; remove the table", v.Source)
		}
	}
	return nil
}

// configAddr is where the engine listens without --addr: the app's
// server.addr, when a layer sets it; a platform's $PORT wins over a file's
// value but not over SERVER_ADDR.
func configAddr() (string, error) {
	v, ok := config.Lookup("server.addr")
	if !ok {
		return "", nil
	}
	if p := os.Getenv("PORT"); p != "" && v.Layer != config.Env && v.Layer != config.DotEnv {
		return ":" + p, nil
	}
	s, _, err := config.GetAs("server.addr", reflect.TypeFor[string]())
	if err != nil {
		return "", err
	}
	return s.(string), nil
}

// configParams are the config call's: a key and the kind to convert it to
// ("" is any: the value as the layer holds it).
type configParams struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
}

// configResult is its result: the value, the layer and where; empty when
// no layer sets the key.
type configResult struct {
	Value any    `json:"value,omitempty"`
	Layer string `json:"layer,omitempty"`
	From  string `json:"from,omitempty"`
}

// configCall answers config: one key, through the layers, converted as
// config.Get converts it. A value that doesn't convert is an err reply
// (bad_value) naming where it was set, never the value.
func configCall(_ context.Context, params json.RawMessage) (any, error) {
	var p configParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.Key == "" {
		return nil, &host.Error{Code: "bad_params", Message: "config: no key"}
	}
	kind := p.Kind
	if kind == "" {
		kind = "any"
	}
	if !host.ConfigKind(kind) {
		return nil, &host.Error{Code: "bad_params", Message: fmt.Sprintf("config: kind %q isn't a config kind", p.Kind)}
	}
	v, ok, err := config.GetAs(p.Key, kindType(kind))
	if err != nil {
		return nil, &host.Error{Code: "bad_value", Message: err.Error()}
	}
	if !ok {
		return configResult{}, nil
	}
	r, _ := config.Lookup(p.Key)
	return configResult{Value: jsonValue(v), Layer: r.Layer.String(), From: r.Source}, nil
}

// kindType is a config kind's Go type (host.ConfigKind): what config
// converts a value of that kind to.
func kindType(k string) reflect.Type {
	if rest, ok := strings.CutPrefix(k, "[]"); ok {
		return reflect.SliceOf(kindType(rest))
	}
	if rest, ok := strings.CutPrefix(k, "map[string]"); ok {
		return reflect.MapOf(reflect.TypeFor[string](), kindType(rest))
	}
	switch k {
	case "string":
		return reflect.TypeFor[string]()
	case "int":
		return reflect.TypeFor[int64]()
	case "float":
		return reflect.TypeFor[float64]()
	case "bool":
		return reflect.TypeFor[bool]()
	case "duration":
		return reflect.TypeFor[time.Duration]()
	}
	return reflect.TypeFor[any]()
}

// jsonValue is a config value as the host gets it: a duration as seconds,
// in lists and tables too.
func jsonValue(v any) any {
	switch x := v.(type) {
	case time.Duration:
		return x.Seconds()
	case []time.Duration:
		out := make([]float64, len(x))
		for i, d := range x {
			out[i] = d.Seconds()
		}
		return out
	case map[string]time.Duration:
		out := make(map[string]float64, len(x))
		for k, d := range x {
			out[k] = d.Seconds()
		}
		return out
	}
	return v
}

func setDotted(m map[string]any, key string, v any) {
	parts := strings.Split(key, ".")
	for _, p := range parts[:len(parts)-1] {
		sub, ok := m[p].(map[string]any)
		if !ok {
			sub = map[string]any{}
			m[p] = sub
		}
		m = sub
	}
	m[parts[len(parts)-1]] = v
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
