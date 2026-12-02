// Package config is an app's vuka.toml at run time: every key resolved
// through six layers, highest first, each key on its own —
//
//  1. the process environment: db.port is DB_PORT;
//  2. env files, read into the environment before ${VAR} expansion, never
//     over a variable the real environment set (web reads .env.local and
//     .env at start; a top-level dotenv = [".env", "!secrets.env"] names
//     more, ! marking one that must exist; those beside the binary too);
//  3. the file --config names, or VUKA_CONFIG;
//  4. vuka.toml beside the binary (the directory of os.Executable);
//  5. the vuka.toml vuka build embeds (under vuka run, or a binary built
//     without vuka build, the module's own vuka.toml);
//  6. declared defaults: Declare, a Section's defaults, Get's argument.
//
// A file overrides another per key, so an ops file restates only what it
// changes. ${VAR} and ${VAR:-default} in a string expand at run time in
// every file; a reference to an unset variable without a default leaves
// the key to the layers below. Get reads one key, Section a typed table,
// and app --config-dump prints each key's value and the layer it came from.
package config

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/vuka-lang/web/v2/internal/dotenv"
)

// Layer is where a key's value came from, Env the highest.
type Layer int

const (
	Env      Layer = iota + 1 // the process environment
	DotEnv                    // an env file
	Explicit                  // --config file or VUKA_CONFIG
	Beside                    // vuka.toml beside the binary
	Embedded                  // the vuka.toml vuka build embedded (or the module's, in development)
	Default                   // a declared default
)

func (l Layer) String() string {
	switch l {
	case Env:
		return "env"
	case DotEnv:
		return "env file"
	case Explicit:
		return "--config"
	case Beside:
		return "beside binary"
	case Embedded:
		return "embedded"
	case Default:
		return "default"
	}
	return "unset"
}

// Value is a key's resolved value: a string, int64, float64, bool or []any
// from a file, a string from the environment, or a declared default as
// declared; Source names the variable, the file:line or the declaration.
type Value struct {
	Key    string
	Value  any
	Layer  Layer
	Source string
}

// ExplicitEnv names the config file to read, as --config does.
const ExplicitEnv = "VUKA_CONFIG"

// executable is os.Executable; a test moves it.
var executable = os.Executable

// buildTime are the tables vuka build reads, whose keys an override file
// can't change.
var buildTime = []string{"fmt", "compile", "vet", "ui", "mounts"}

type layerFile struct {
	layer   Layer
	name    string
	entries map[string]entry
}

type decl struct {
	val  any
	from string
}

var st struct {
	sync.Mutex
	embedded  []byte
	explicit  string // from --config
	dump      bool
	defaults  map[string]decl
	sections  map[string]*section
	asked     map[string]bool
	buildTime []string
	project   string // Project's file: the base layer in place of the module's
	hosted    bool   // Project was called: no file beside the binary

	loaded   bool
	files    []layerFile
	envSet   map[string][2]string // variable → the env file config read it from, and the value
	warnings []string
	loadErr  error
	getErrs  []error
	booted   bool
	dumped   bool
}

func init() { os.Args = takeArgs(os.Args) }

// takeArgs removes --config file, --config=file and --config-dump (one
// dash too) from args, before a flag package sees them.
func takeArgs(args []string) []string {
	if len(args) == 0 {
		return args
	}
	out := []string{args[0]}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		name := strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		switch {
		case name == "config-dump" && a != name:
			st.dump = true
		case name == "config" && a != name && i+1 < len(args):
			st.explicit = args[i+1]
			i++
		case strings.HasPrefix(name, "config=") && a != name:
			st.explicit = strings.TrimPrefix(name, "config=")
		default:
			out = append(out, a)
		}
	}
	return out
}

// Embed registers the vuka.toml a binary carries. vuka build calls it from
// a file it generates in the main package; with --config-dump, it prints
// the effective config and exits, before main runs.
func Embed(src []byte) {
	st.Lock()
	st.embedded = slices.Clone(src)
	st.loaded = false
	dump := st.dump
	secs := make([]*section, 0, len(st.sections))
	for _, s := range st.sections {
		secs = append(secs, s)
	}
	st.Unlock()
	for _, s := range secs {
		s.reset()
	}
	if dump {
		Boot()
	}
}

// Declare declares key's default: the value it has when no layer sets it.
// A framework table's decoder declares its keys; two different defaults
// for one key panic.
func Declare(key string, v any) { declare(key, v, callerOf(2)) }

func declare(key string, v any, from string) {
	st.Lock()
	defer st.Unlock()
	if st.defaults == nil {
		st.defaults = map[string]decl{}
	}
	if d, ok := st.defaults[key]; ok && !reflect.DeepEqual(d.val, v) {
		panic(fmt.Sprintf("config: two defaults for %s: %v (%s) and %v (%s)", key, d.val, d.from, v, from))
	}
	st.defaults[key] = decl{v, from}
}

// BuildTime declares keys (or whole tables) that only the vuka command
// reads, as [ui] and [compile] are: an override file setting one gets a
// warning instead of being silently ignored.
func BuildTime(keys ...string) {
	st.Lock()
	defer st.Unlock()
	st.buildTime = append(st.buildTime, keys...)
}

func isBuildTime(key string) bool {
	for _, p := range append(slices.Clip(buildTime), st.buildTime...) {
		if key == p || strings.HasPrefix(key, p+".") {
			return true
		}
	}
	return false
}

// EnvName is the environment variable of key: db.port is DB_PORT.
func EnvName(key string) string {
	return strings.ToUpper(strings.NewReplacer(".", "_", "-", "_").Replace(key))
}

func load() {
	if st.loaded {
		return
	}
	st.loaded, st.files, st.warnings, st.envSet = true, nil, nil, map[string][2]string{}
	var errs []error
	read := func(layer Layer, path, name string, required bool) {
		b, err := os.ReadFile(path)
		if err != nil {
			if required || !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("config: reading %s: %w", name, err))
			}
			return
		}
		e, err := parseTOML(name, b)
		if err != nil {
			errs = append(errs, err)
			return
		}
		st.files = append(st.files, layerFile{layer, name, e})
	}
	seen := map[string]bool{}
	explicit := st.explicit
	if explicit == "" {
		explicit = os.Getenv(ExplicitEnv)
	}
	if explicit != "" {
		read(Explicit, explicit, explicit, true)
		seen[realPath(explicit)] = true
	}
	module := ""
	if st.embedded == nil {
		// without an embedded copy the module's file is the base, even
		// when it is also beside the binary (go build -o . at the root)
		if st.hosted {
			module = st.project
		} else {
			module = moduleConfig()
		}
		if module != "" {
			seen[realPath(module)] = true
		}
	}
	exeDir := ""
	if exe, err := executable(); err == nil && !st.hosted {
		exeDir = filepath.Dir(realPath(exe))
		if p := filepath.Join(exeDir, "vuka.toml"); !seen[realPath(p)] {
			read(Beside, p, p, false)
			seen[realPath(p)] = true
		}
	}
	if st.embedded != nil {
		e, err := parseTOML("vuka.toml (embedded)", st.embedded)
		if err != nil {
			errs = append(errs, err)
		} else {
			st.files = append(st.files, layerFile{Embedded, "vuka.toml (embedded)", e})
		}
	} else if module != "" && module != explicit {
		read(Embedded, module, module, false)
	}
	for _, f := range st.files {
		if f.layer != Explicit && f.layer != Beside {
			continue
		}
		for _, k := range sortedKeys(f.entries) {
			if isBuildTime(k) {
				w := fmt.Sprintf("config: %s sets %s, which vuka build reads: changing it at run time does nothing; rebuild instead", f.entries[k].at(), k)
				st.warnings = append(st.warnings, w)
				log.Print(w)
			}
		}
	}
	errs = append(errs, loadEnvFiles(exeDir)...)
	st.loadErr = errors.Join(errs...)
}

// loadEnvFiles reads the env files dotenv names (relative to the working
// directory) and .env.local and .env beside the binary, the first winning,
// never over a variable already set.
func loadEnvFiles(exeDir string) []error {
	var names []string
	if v, _, ok := fileValue("dotenv"); ok {
		switch l := v.val.(type) {
		case string:
			names = []string{l}
		case []any:
			for _, it := range l {
				s, ok := it.(string)
				if !ok {
					return []error{fmt.Errorf("%s: dotenv lists file names: [\".env\", \"!secrets.env\"]", v.at())}
				}
				names = append(names, s)
			}
		default:
			return []error{fmt.Errorf("%s: dotenv lists file names: [\".env\", \"!secrets.env\"]", v.at())}
		}
	}
	type envFile struct {
		path, name string
		required   bool
	}
	var files []envFile
	cwd, _ := os.Getwd()
	for _, n := range names {
		req := strings.HasPrefix(n, "!")
		n = strings.TrimPrefix(n, "!")
		p := n
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, n)
		}
		files = append(files, envFile{p, n, req})
	}
	if exeDir != "" && realPath(exeDir) != realPath(cwd) {
		for _, n := range []string{".env.local", ".env"} {
			files = append(files, envFile{filepath.Join(exeDir, n), filepath.Join(exeDir, n), false})
		}
	}
	var errs []error
	vars := map[string]string{}
	from := map[string]string{}
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		data, err := os.ReadFile(f.path)
		if err != nil {
			if f.required || !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("config: dotenv names %s, which must exist: %w", f.name, err))
			}
			continue
		}
		pairs, err := dotenv.Parse(f.name, data, os.LookupEnv, vars)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, p := range pairs {
			if strings.HasPrefix(p.Key, "VUKA_") {
				log.Printf("config: %s sets %s, which only the real environment may set: ignored", f.name, p.Key)
				continue
			}
			vars[p.Key], from[p.Key] = p.Value, f.name
		}
	}
	for k, v := range vars {
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
			st.envSet[k] = [2]string{from[k], v}
		}
	}
	return errs
}

// moduleConfig is the vuka.toml of the module holding the working
// directory, as vuka run reads it: the first found walking up to go.mod.
func moduleConfig() string {
	d, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		p := filepath.Join(d, "vuka.toml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return ""
		}
		up := filepath.Dir(d)
		if up == d {
			return ""
		}
		d = up
	}
}

func realPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// fileValue is key's entry in the highest file setting it.
func fileValue(key string) (entry, Layer, bool) {
	for _, f := range st.files {
		if e, ok := f.entries[key]; ok {
			return e, f.layer, true
		}
	}
	return entry{}, 0, false
}

// resolve is key's value through the layers. st is locked and loaded.
func resolve(key string) (Value, bool) {
	name := EnvName(key)
	if v, ok := os.LookupEnv(name); ok && v != "" {
		if f, ok := st.envSet[name]; ok && v == f[1] {
			return Value{key, v, DotEnv, f[0] + " (" + name + ")"}, true
		}
		if dotenv.FromFile(name) {
			return Value{key, v, DotEnv, "env file (" + name + ")"}, true
		}
		return Value{key, v, Env, name}, true
	}
	for _, f := range st.files {
		e, ok := f.entries[key]
		if !ok {
			continue
		}
		if v, ok := expandValue(e.val); ok {
			return Value{key, v, f.layer, e.at()}, true
		}
	}
	if d, ok := st.defaults[key]; ok {
		return Value{key, d.val, Default, d.from}, true
	}
	return Value{Key: key}, false
}

// expandValue expands ${VAR} in v's strings; ok is false when one names an
// unset variable without a default.
func expandValue(v any) (any, bool) {
	switch v := v.(type) {
	case string:
		return expand(v)
	case []any:
		out := make([]any, len(v))
		for i, it := range v {
			x, ok := expandValue(it)
			if !ok {
				return nil, false
			}
			out[i] = x
		}
		return out, true
	}
	return v, true
}

// expand replaces ${VAR} and ${VAR:-default}; $$ is a dollar sign.
func expand(s string) (string, bool) {
	if !strings.Contains(s, "$") {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "$$"):
			b.WriteByte('$')
			i++
		case strings.HasPrefix(s[i:], "${"):
			end := strings.IndexByte(s[i:], '}')
			if end < 0 {
				b.WriteString(s[i:])
				return b.String(), true
			}
			name, def, hasDef := strings.Cut(s[i+2:i+end], ":-")
			v, ok := os.LookupEnv(name)
			switch {
			case ok && v != "":
				b.WriteString(v)
			case hasDef:
				b.WriteString(def)
			case !ok:
				return "", false
			}
			i += end
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String(), true
}

// Lookup is key's value and the layer it came from; false when no layer
// sets it.
func Lookup(key string) (Value, bool) {
	st.Lock()
	defer st.Unlock()
	load()
	return resolve(key)
}

// Get returns key as a T (a string, bool, number, time.Duration, *url.URL,
// a TextUnmarshaler or a slice of those), resolved through the layers: an
// env var overrides every file. When no layer sets key it returns the
// declared default, else def, else the zero value. A value that doesn't
// convert gives the same and is an error of the next Boot (web's Build).
func Get[T any](key string, def ...T) T {
	st.Lock()
	defer st.Unlock()
	load()
	if st.asked == nil {
		st.asked = map[string]bool{}
	}
	st.asked[key] = true
	var v T
	fallback := func() T {
		if len(def) > 0 {
			return def[0]
		}
		var zero T
		return zero
	}
	r, ok := resolve(key)
	if !ok {
		return fallback()
	}
	if err := assign(reflect.ValueOf(&v).Elem(), r.Value); err != nil {
		err = valueError(r, err)
		if st.booted {
			log.Print(err)
		} else {
			st.getErrs = append(st.getErrs, err)
		}
		return fallback()
	}
	return v
}

// valueError names where a bad value is written, never the value.
func valueError(r Value, err error) error {
	switch r.Layer {
	case Env, DotEnv:
		return fmt.Errorf("config: environment variable %s (%s): %v", EnvName(r.Key), r.Key, err)
	case Default:
		return fmt.Errorf("config: the default of %s (%s): %v", r.Key, r.Source, err)
	}
	return fmt.Errorf("%s: %s: %v", r.Source, r.Key, err)
}

// Warnings are the load's warnings: override files setting build-time keys.
func Warnings() []string {
	st.Lock()
	defer st.Unlock()
	load()
	return slices.Clone(st.warnings)
}

// Boot loads the config and decodes every Section, returning every
// problem at once (web's Build calls it). With --config-dump, it prints
// the effective config and exits.
func Boot() error {
	st.Lock()
	load()
	errs := []error{st.loadErr}
	names := sortedKeys(st.sections)
	secs := make([]*section, len(names))
	for i, n := range names {
		secs[i] = st.sections[n]
	}
	st.Unlock()
	for _, s := range secs {
		errs = append(errs, s.decode())
	}
	st.Lock()
	errs = append(errs, st.getErrs...)
	st.getErrs, st.booted = nil, true
	dump := st.dump && !st.dumped
	st.dumped = st.dumped || dump
	st.Unlock()
	err := errors.Join(errs...)
	if dump {
		Dump(os.Stdout)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	return err
}

// Dump writes the effective config: every key a file sets, a default
// declares or Get asked, its value (a secret's masked) and the layer it
// came from.
func Dump(w io.Writer) error {
	st.Lock()
	load()
	secs := make([]*section, 0, len(st.sections))
	for _, s := range st.sections {
		secs = append(secs, s)
	}
	st.Unlock()
	keys := map[string]bool{}
	for _, s := range secs {
		s.decode()
		for _, k := range s.dynamicKeys() {
			keys[k] = true
		}
	}
	st.Lock()
	defer st.Unlock()
	for _, f := range st.files {
		for k := range f.entries {
			keys[k] = true
		}
	}
	for k := range st.defaults {
		keys[k] = true
	}
	for k := range st.asked {
		keys[k] = true
	}
	for _, f := range st.files {
		fmt.Fprintf(w, "# %s: %s\n", f.layer, f.name)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tVALUE\tLAYER\tFROM")
	for _, k := range sortedKeys(keys) {
		r, ok := resolve(k)
		if !ok {
			fmt.Fprintf(tw, "%s\t-\tunset\t%s\n", k, unsetWhy(k))
			continue
		}
		from := r.Source
		if (r.Layer == Explicit || r.Layer == Beside) && isBuildTime(k) {
			from += " (read by vuka build: no effect at run time)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k, show(k, r.Value), r.Layer, from)
	}
	return tw.Flush()
}

func unsetWhy(key string) string {
	if e, _, ok := fileValue(key); ok {
		return e.at() + " names an unset variable"
	}
	return EnvName(key) + " unset"
}

func show(key string, v any) string {
	if secret(key) {
		return "******"
	}
	switch v := v.(type) {
	case string:
		return strconv.Quote(v)
	case []any:
		parts := make([]string, len(v))
		for i, it := range v {
			parts[i] = show("", it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case fmt.Stringer:
		return strconv.Quote(v.String())
	}
	return fmt.Sprint(v)
}

// secret reports whether key's value is masked in the dump.
func secret(key string) bool {
	last := strings.ToLower(key[strings.LastIndexByte(key, '.')+1:])
	for _, w := range []string{"password", "passwd", "secret", "token", "dsn", "credential", "private", "api_key", "apikey"} {
		if strings.Contains(last, w) {
			return true
		}
	}
	return last == "key" || strings.HasSuffix(last, "_key")
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
