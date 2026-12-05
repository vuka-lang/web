package config

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// A process serving an app it isn't the binary of — a host engine serving
// a Python app's pages — reads that app's configuration with the calls
// below: the same layers and conversions as a Go app's, declared at run
// time from what the app declared in its own language.

// Project names the app's vuka.toml for a process that isn't the app's own
// binary: the file is the base layer (the "embedded" one, as the module's
// file is under vuka run; "" for none), and nothing is read beside the
// binary, which is the engine's, not the app's. Call it before anything
// reads the config.
func Project(path string) {
	st.Lock()
	defer st.Unlock()
	// A new hosted app: the tables the previous one declared at run time
	// (DeclareTable) go with it. An engine process serves several apps in
	// its life — an embedded engine rebuilt on a markup save, the
	// conformance suite's cases — and each declares its own tables; only
	// one hosted app's configuration is live at a time.
	for name, s := range st.sections {
		if !s.runtimeDecl {
			continue
		}
		delete(st.sections, name)
		for _, l := range s.leaves {
			delete(st.defaults, l.key)
		}
	}
	st.project, st.hosted, st.loaded = path, true, false
}

// Field is a key of a table declared at run time: its name in the table,
// dotted for a sub-table's ("smtp.host" is [pay.smtp] host), and the Go
// type its value converts to.
type Field struct {
	Key  string
	Type reflect.Type
}

// Table is a table declared at run time by DeclareTable.
type Table struct {
	s      *section
	fields []Field
	index  map[string][]int
}

// DeclareTable declares the table [name] as Section does, for a caller
// knowing its keys only at run time: fields are its keys, defaults their
// values when no layer sets them, written as a file would write them (a
// duration as "30s"), from where it was declared. What Section panics on
// is an error here, as is a default that doesn't convert.
func DeclareTable(name string, fields []Field, defaults map[string]any, from string) (t *Table, err error) {
	typ, index, err := tableType(fields)
	if err != nil {
		return nil, fmt.Errorf("config: [%s] at %s: %v", name, from, err)
	}
	def := reflect.New(typ).Elem()
	var errs []error
	for _, k := range sortedKeys(defaults) {
		at, ok := index[k]
		if !ok {
			errs = append(errs, fmt.Errorf("config: [%s] at %s: a default for %s, which isn't one of its keys", name, from, k))
			continue
		}
		if err := assign(def.FieldByIndex(at), defaults[k]); err != nil {
			errs = append(errs, valueError(Value{Key: name + "." + k, Layer: Default, Source: "[" + name + "] at " + from}, err))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	defer func() {
		if r := recover(); r != nil {
			t, err = nil, fmt.Errorf("%v", r)
		}
	}()
	s := register(name, from, def)
	st.Lock()
	s.runtimeDecl = true
	st.Unlock()
	return &Table{s: s, fields: fields, index: index}, nil
}

// Values is the table, decoded on first use: each field's value by its
// key, as its type. The error is Boot's for the table: a key no field
// takes, a value that doesn't convert.
func (t *Table) Values() (map[string]any, error) {
	if err := t.s.decode(); err != nil {
		return nil, err
	}
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	out := make(map[string]any, len(t.fields))
	for _, f := range t.fields {
		out[f.Key] = t.s.val.FieldByIndex(t.index[f.Key]).Interface()
	}
	return out, nil
}

// tableType is a struct type with a field per key — a nested struct per
// sub-table — each named by a toml tag, and each key's index in it.
func tableType(fields []Field) (reflect.Type, map[string][]int, error) {
	type node struct {
		typ  reflect.Type
		kids map[string]*node
	}
	root := &node{kids: map[string]*node{}}
	keys := make([]string, 0, len(fields))
	for _, f := range fields {
		if f.Type == nil {
			return nil, nil, fmt.Errorf("key %s has no type", f.Key)
		}
		if slices.Contains(keys, f.Key) {
			return nil, nil, fmt.Errorf("key %s twice", f.Key)
		}
		keys = append(keys, f.Key)
		n := root
		parts := strings.Split(f.Key, ".")
		for i, p := range parts {
			if p == "" {
				return nil, nil, fmt.Errorf("key %q: an empty part", f.Key)
			}
			if n.typ != nil {
				return nil, nil, fmt.Errorf("key %s is under %s, which is a key, not a table", f.Key, strings.Join(parts[:i], "."))
			}
			c := n.kids[p]
			if c == nil {
				c = &node{kids: map[string]*node{}}
				n.kids[p] = c
			}
			n = c
		}
		if len(n.kids) > 0 {
			return nil, nil, fmt.Errorf("key %s is a table of other keys too", f.Key)
		}
		if !scalar(f.Type) && f.Type.Kind() != reflect.Map {
			return nil, nil, fmt.Errorf("key %s: a %s isn't a value", f.Key, f.Type)
		}
		n.typ = f.Type
	}
	index := map[string][]int{}
	var build func(n *node, prefix string, at []int) reflect.Type
	build = func(n *node, prefix string, at []int) reflect.Type {
		names := make([]string, 0, len(n.kids))
		for k := range n.kids {
			names = append(names, k)
		}
		sort.Strings(names)
		sf := make([]reflect.StructField, len(names))
		for i, k := range names {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			here := append(slices.Clip(at), i)
			c := n.kids[k]
			typ := c.typ
			if typ == nil {
				typ = build(c, key, here)
			} else {
				index[key] = here
			}
			sf[i] = reflect.StructField{Name: fmt.Sprintf("F%d", i), Type: typ, Tag: reflect.StructTag(`toml:"` + k + `"`)}
		}
		return reflect.StructOf(sf)
	}
	return build(root, "", nil), index, nil
}

// GetAs is Get for a type known only at run time: key's value as a t, and
// whether a layer sets it. A value that doesn't convert is an error naming
// where it was set, never the value.
func GetAs(key string, t reflect.Type) (any, bool, error) {
	st.Lock()
	defer st.Unlock()
	load()
	if st.asked == nil {
		st.asked = map[string]bool{}
	}
	st.asked[key] = true
	r, ok := resolve(key)
	if !ok {
		return nil, false, nil
	}
	v := reflect.New(t).Elem()
	if err := assign(v, r.Value); err != nil {
		return nil, true, valueError(r, err)
	}
	return v.Interface(), true, nil
}

// FileKeys are the keys each file sets, highest layer first, each with
// the file and line setting it: a key set in two files is listed twice.
func FileKeys() []Value {
	st.Lock()
	defer st.Unlock()
	load()
	var out []Value
	for _, f := range st.files {
		for _, k := range sortedKeys(f.entries) {
			e := f.entries[k]
			out = append(out, Value{Key: k, Value: e.val, Layer: f.layer, Source: e.at()})
		}
	}
	return out
}
