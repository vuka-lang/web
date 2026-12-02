package web

import (
	"context"
	"fmt"
	"reflect"

	"github.com/vuka-lang/vuka/v2/diag"
)

// VarFunc is a context processor giving the one template variable name,
// whose value is what fn returns: a processor whose variables have no Go
// struct, because a program outside Go computes them and templates
// outside Go code read them (package ui/live/host's trees, which read
// through ui.VarSourceOf). It runs as every processor does — on the
// first read of the request or live event, its result shared by every
// later read, again on a live page when an input it recorded changed
// (RecordInput) or RefreshVars names it — and Go code reads it with
// Var[any] or VarErr[any]. List it in ContextProcessors; Auth may wrap
// it, Browser and Personal too.
func VarFunc(name string, fn func(ctx context.Context) (any, error)) Processor {
	return Processor{dyn: &dynVar{name: name, fn: fn}}
}

type dynVar struct {
	name string
	fn   func(context.Context) (any, error)
}

// dynVars is a VarFunc's result, its value the struct's one field.
type dynVars struct{ V any }

var dynVarsType = reflect.TypeFor[dynVars]()

// compileDyn is the processor of a VarFunc: its result the dynVars of fn's
// value, its one variable the field.
func compileDyn(a *App, w Processor) (*varProc, error) {
	d := w.dyn
	name := fmt.Sprintf("web.VarFunc(%q)", d.name)
	if !isVarName(d.name) || d.fn == nil {
		return nil, diag.New("E0425", "%s: a variable's name is a letter or _, then letters, digits and _, and its func isn't nil", name).
			WithHelp("web.VarFunc(\"site\", func(ctx context.Context) (any, error) { … })")
	}
	switch {
	case w.gated && len(w.gates) == 0:
		return nil, diag.New("E0425", "web.Auth(%s) has no gate", name)
	case w.gated && len(a.varGuards) == 0:
		return nil, diag.New("E0404", "web.Auth(%s): the app has nothing guarding variables", name).WithHelp("add the module whose gates these are (auth.Module)")
	case w.personal && !w.browser:
		return nil, diag.New("E0425", "web.Personal(%s) outside web.Browser", name)
	}
	fn := func(ctx context.Context) (dynVars, error) {
		v, err := d.fn(ctx)
		return dynVars{v}, err
	}
	p := &varProc{fn: reflect.ValueOf(fn), name: name, where: name, typ: dynVarsType,
		gates: flattenGates(w.gates), browser: w.browser, personal: w.personal}
	p.fields = []*varField{{name: d.name, index: 0, typ: dynVarsType.Field(0).Type, proc: p}}
	return p, nil
}

func isVarName(s string) bool {
	for i, r := range s {
		switch {
		case r == '_', 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z':
		case i > 0 && '0' <= r && r <= '9':
		default:
			return false
		}
	}
	return s != ""
}
