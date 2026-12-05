package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// Handle is a typed table of vuka.toml, declared once with Section.
type Handle[T any] struct{ s *section }

// Section declares the app's table [name], decoded over defaults into a T:
// a struct whose fields are keys (named by a toml tag, else the field's
// name in snake_case; a nested struct is a sub-table [name.sub]; a
// map[string]V field takes whatever keys the files give it), or a
// map[string]V itself. Each key resolves through the layers on its own, so
// PAY_RETRIES overrides [pay] retries. A key of [name] no field takes is an
// error of Boot naming its file and line. Declare it once, in a package
// variable — two Sections of one table panic:
//
//	var Pay = config.Section("pay", PayConfig{Retries: 3, Timeout: 30 * time.Second})
//
// then Pay.Get() anywhere.
func Section[T any](name string, defaults T) *Handle[T] {
	return &Handle[T]{register(name, callerOf(2), reflect.ValueOf(&defaults).Elem())}
}

// register declares the table [name] decoded over def, declared at from;
// it panics on what Section panics on.
func register(name, from string, def reflect.Value) *section {
	if name == "" || strings.ContainsAny(name, " []") {
		panic(fmt.Sprintf("config: %s: Section(%q): a table's name is a dotted key, like \"pay\" or \"pay.cards\"", from, name))
	}
	if isBuildTime(name) {
		panic(fmt.Sprintf("config: %s: [%s] is read by vuka build; name the app's table something else", from, name))
	}
	s := &section{name: name, from: from, def: def}
	s.walk(s.def.Type(), name, nil)
	st.Lock()
	if st.sections == nil {
		st.sections = map[string]*section{}
	}
	if prev, dup := st.sections[name]; dup {
		st.Unlock()
		panic(fmt.Sprintf("config: [%s] has two owners: Section at %s and at %s; declare it once and share the handle", name, prev.from, from))
	}
	st.sections[name] = s
	st.Unlock()
	for _, l := range s.leaves {
		declare(l.key, s.def.FieldByIndex(l.index).Interface(), "["+name+"] at "+from)
	}
	return s
}

// Get is the table, decoded on first use. A table that doesn't decode
// panics with the error Boot (web's Build) reports first.
func (h *Handle[T]) Get() T {
	if err := h.s.decode(); err != nil {
		panic(err)
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.s.val.Interface().(T)
}

// Name is the table's name.
func (h *Handle[T]) Name() string { return h.s.name }

type leaf struct {
	key   string
	index []int
	typ   reflect.Type
}

type mapField struct {
	prefix string
	index  []int // nil: the section is the map
	typ    reflect.Type
	elem   *section // the element's keys, when it is a struct
}

type section struct {
	name   string
	from   string
	def    reflect.Value
	leaves []leaf
	maps   []mapField
	// runtimeDecl marks a table declared at run time (DeclareTable): a
	// hosted app's, which the next Project forgets.
	runtimeDecl bool

	mu   sync.Mutex
	done bool
	val  reflect.Value
	err  error
	dyn  []string
}

func (s *section) walk(t reflect.Type, prefix string, index []int) {
	switch {
	case t.Kind() == reflect.Map:
		if t.Key().Kind() != reflect.String {
			panic(fmt.Sprintf("config: %s: [%s] is a %s; a table's keys are strings", s.from, prefix, t))
		}
		m := mapField{prefix: prefix, index: index, typ: t}
		if et := t.Elem(); et.Kind() == reflect.Struct && !scalar(et) {
			m.elem = &section{from: s.from}
			m.elem.walk(et, "", nil)
		}
		s.maps = append(s.maps, m)
		return
	case t.Kind() != reflect.Struct || scalar(t):
		panic(fmt.Sprintf("config: %s: Section(%q) takes a struct or a map[string]V, not a %s", s.from, s.name, t))
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if name == "-" {
			continue
		}
		at := append(slices.Clip(index), i)
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			s.walk(f.Type, prefix, at)
			continue
		}
		if name == "" {
			name = snake(f.Name)
		}
		key := name
		if prefix != "" {
			key = prefix + "." + name
		}
		switch {
		case f.Type.Kind() == reflect.Pointer && !scalar(f.Type):
			panic(fmt.Sprintf("config: %s: field %s of [%s] is a pointer; use the value type", s.from, f.Name, s.name))
		case scalar(f.Type):
			s.leaves = append(s.leaves, leaf{key, at, f.Type})
		default:
			s.walk(f.Type, key, at)
		}
	}
}

// snake is a field's key: RetryCount is retry_count, APIKey is api_key.
func snake(name string) string {
	var b strings.Builder
	r := []rune(name)
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1]) && unicode.IsUpper(r[i-1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}

func callerOf(skip int) string {
	if _, file, line, ok := runtime.Caller(skip); ok {
		return fmt.Sprintf("%s:%d", filepath.Join(filepath.Base(filepath.Dir(file)), filepath.Base(file)), line)
	}
	return "?"
}

func (s *section) dynamicKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.dyn)
}

func (s *section) reset() {
	s.mu.Lock()
	s.done, s.err, s.dyn = false, nil, nil
	s.mu.Unlock()
}

// decode resolves every key of the table, once.
func (s *section) decode() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return s.err
	}
	st.Lock()
	defer st.Unlock()
	load()
	v := reflect.New(s.def.Type()).Elem()
	v.Set(s.def)
	var errs []error
	for _, l := range s.leaves {
		r, ok := resolve(l.key)
		if !ok || r.Layer == Default {
			continue
		}
		if err := assign(v.FieldByIndex(l.index), r.Value); err != nil {
			errs = append(errs, valueError(r, err))
		}
	}
	s.dyn = nil
	for _, m := range s.maps {
		errs = append(errs, s.decodeMap(v, m))
	}
	errs = append(errs, s.unknown()...)
	s.val, s.err, s.done = v, errors.Join(errs...), true
	return s.err
}

func (s *section) decodeMap(v reflect.Value, m mapField) error {
	dst := v
	if m.index != nil {
		dst = v.FieldByIndex(m.index)
	}
	out := reflect.MakeMap(m.typ)
	if !dst.IsNil() {
		for it := dst.MapRange(); it.Next(); {
			out.SetMapIndex(it.Key(), it.Value())
		}
	}
	var names []string
	for _, f := range st.files {
		for k := range f.entries {
			rest, ok := strings.CutPrefix(k, m.prefix+".")
			if !ok {
				continue
			}
			if m.elem != nil {
				rest, _, _ = strings.Cut(rest, ".")
			}
			if !slices.Contains(names, rest) {
				names = append(names, rest)
			}
		}
	}
	slices.Sort(names)
	var errs []error
	for _, n := range names {
		ev := reflect.New(m.typ.Elem()).Elem()
		if old := out.MapIndex(reflect.ValueOf(n).Convert(m.typ.Key())); old.IsValid() {
			ev.Set(old)
		}
		if m.elem == nil {
			key := m.prefix + "." + n
			s.dyn = append(s.dyn, key)
			if r, ok := resolve(key); ok {
				if err := assign(ev, r.Value); err != nil {
					errs = append(errs, valueError(r, err))
				}
			}
		} else {
			for _, l := range m.elem.leaves {
				key := m.prefix + "." + n + "." + l.key
				s.dyn = append(s.dyn, key)
				if r, ok := resolve(key); ok {
					if err := assign(ev.FieldByIndex(l.index), r.Value); err != nil {
						errs = append(errs, valueError(r, err))
					}
				}
			}
		}
		out.SetMapIndex(reflect.ValueOf(n).Convert(m.typ.Key()), ev)
	}
	dst.Set(out)
	return errors.Join(errs...)
}

// unknown are the keys of [name] in the files that no field takes.
func (s *section) unknown() []error {
	var known []string
	for _, l := range s.leaves {
		known = append(known, l.key)
	}
	var errs []error
	for _, f := range st.files {
		for _, k := range sortedKeys(f.entries) {
			if k != s.name && !strings.HasPrefix(k, s.name+".") || slices.Contains(known, k) || s.inMap(k) {
				continue
			}
			if sectionOwns(k, s) {
				continue
			}
			e := f.entries[k]
			rel := strings.TrimPrefix(k, s.name+".")
			msg := fmt.Sprintf("%s: unknown key %s in [%s]", e.at(), rel, s.name)
			var rels []string
			for _, kk := range known {
				rels = append(rels, strings.TrimPrefix(kk, s.name+"."))
			}
			if near := closest(rel, rels); near != "" {
				msg += fmt.Sprintf(": did you mean %s?", near)
			}
			if len(rels) > 0 {
				msg += fmt.Sprintf(" its keys are %s", strings.Join(rels, ", "))
			}
			errs = append(errs, fmt.Errorf("%s (declared by Section at %s)", msg, s.from))
		}
	}
	return errs
}

// sectionOwns reports whether another Section, below s, declares k's table.
func sectionOwns(k string, s *section) bool {
	for name := range st.sections {
		if name != s.name && strings.HasPrefix(name, s.name+".") && strings.HasPrefix(k, name+".") {
			return true
		}
	}
	return false
}

func (s *section) inMap(k string) bool {
	for _, m := range s.maps {
		rest, ok := strings.CutPrefix(k, m.prefix+".")
		if !ok {
			continue
		}
		if m.elem == nil {
			return true
		}
		_, sub, ok := strings.Cut(rest, ".")
		return ok && slices.ContainsFunc(m.elem.leaves, func(l leaf) bool { return l.key == sub })
	}
	return false
}

// closest is the known key nearest to k, when one is a typo away.
func closest(k string, known []string) string {
	best, bestD := "", 3
	for _, c := range known {
		if d := distance(k, c); d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
