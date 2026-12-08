package conformance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// env is one call's interpretation: what its operations read and what
// they wrote.
type env struct {
	h       *refHost
	ctx     context.Context
	page    *conformance.Page
	call    string
	state   map[string]any
	args    map[string]any
	data    any
	req     params // an endpoint's request
	p       params // the call's params
	uploads map[string]any
	out     outcome
}

// outcome is what a call's operations wrote beside the state.
type outcome struct {
	session  map[string]any // set, delete, cycle, sign_in, sign_out
	flash    []map[string]any
	navigate map[string]any
	patch    map[string]any
	events   []map[string]any
	result   any
	hasRes   bool
	refresh  []string
	streams  map[string][]map[string]any
	track    []map[string]any
	untrack  []string
	errors   map[string][]string
	redirect string
	refuse   map[string]any
	respond  map[string]any
	stream   *refStream // a streamed response's body (refstream.go)
}

func (h *refHost) env(ctx context.Context, p params, pg *conformance.Page, st map[string]any, call string) *env {
	return &env{h: h, ctx: ctx, page: pg, call: call, state: st, args: map[string]any{}, p: p}
}

func (o *outcome) sessionWrite() map[string]any {
	if len(o.session) == 0 {
		return nil
	}
	return o.session
}

// result is the call's result: its state, the page's topics, and what
// its operations wrote.
func (e *env) result(call string) map[string]any {
	st := map[string]any{}
	for _, f := range e.page.Fields {
		if hostKind(f.Kind) {
			st[f.Name] = e.state[f.Name]
		}
	}
	res := map[string]any{"state": st}
	if e.page.Subscribe != "" && call != "load" {
		res["subscribe"] = e.topics()
	}
	if call == "load" {
		return res
	}
	o := &e.out
	if w := o.sessionWrite(); w != nil {
		res["session"] = w
	}
	if len(o.flash) > 0 {
		res["flash"] = o.flash
	}
	if len(o.streams) > 0 {
		res["streams"] = o.streams
	}
	if len(o.track) > 0 {
		res["track"] = o.track
	}
	if len(o.untrack) > 0 {
		res["untrack"] = o.untrack
	}
	if call == "mount" {
		return res
	}
	if len(o.refresh) > 0 {
		res["refresh"] = o.refresh
	}
	if o.errors != nil {
		res["errors"] = o.errors
	}
	if o.navigate != nil {
		res["navigate"] = o.navigate
	}
	if o.patch != nil {
		res["patch"] = o.patch
	}
	if len(o.events) > 0 {
		res["events"] = o.events
	}
	if o.hasRes {
		res["result"] = o.result
	}
	return res
}

var holeRe = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// topics is the page's subscribe template, expanded over its state.
func (e *env) topics() []string {
	t := holeRe.ReplaceAllStringFunc(e.page.Subscribe, func(h string) string {
		return text(e.state[h[1:len(h)-1]])
	})
	return []string{t}
}

// run runs the operations in order; one ending the call (redirect,
// refuse, respond) stops them.
func (e *env) run(ops []conformance.Op) error {
	for _, op := range ops {
		stop, err := e.op(op)
		if err != nil || stop {
			return err
		}
	}
	return nil
}

func (e *env) op(op conformance.Op) (stop bool, err error) {
	name := conformance.OpName(op)
	ev := func(k string) any {
		if err != nil {
			return nil
		}
		var v any
		v, err = e.eval(op[k])
		return v
	}
	switch name {
	case "set":
		v := ev("to")
		e.state[str(op["set"])] = v
	case "store":
		v := ev("to")
		e.h.mu.Lock()
		e.h.store[str(op["store"])] = v
		e.h.mu.Unlock()
	case "publish":
		topic, data := ev("publish"), ev("data")
		if err == nil {
			err = e.h.engine().Call(e.ctx, "publish", map[string]any{"topic": text(topic), "data": data}, nil)
		}
	case "fail":
		// an exception is an internal error: its message the visitor's in
		// development only, as a Go handler's plain error is
		msg := "internal error"
		if e.h.dev {
			msg = str(op["fail"])
		}
		return true, &host.Error{Code: "internal", Message: msg}
	case "invalid":
		e.out.errors = map[string][]string{}
		for k, v := range op["invalid"].(map[string]any) {
			e.out.errors[k] = []string{text(v)}
		}
	case "flash":
		lvl := str(op["level"])
		if lvl == "" {
			lvl = "info"
		}
		e.out.flash = append(e.out.flash, map[string]any{"level": lvl, "text": text(ev("flash"))})
	case "session_set":
		v := ev("to")
		e.session("set")[str(op["session_set"])] = v
	case "session_delete":
		k := str(op["session_delete"])
		delete(e.session("set"), k)
		d, _ := e.out.session["delete"].([]string)
		e.out.session["delete"] = append(d, k)
	case "cycle":
		e.session("")["cycle"] = true
	case "sign_in":
		e.session("")["sign_in"] = map[string]any{"user": text(ev("sign_in"))}
	case "sign_out":
		e.session("")["sign_out"] = true
	case "navigate":
		e.out.navigate = map[string]any{"url": text(ev("navigate"))}
	case "patch":
		e.out.patch = map[string]any{"url": text(ev("patch"))}
	case "push_event":
		e.out.events = append(e.out.events, map[string]any{"name": str(op["push_event"]), "detail": ev("detail")})
	case "result":
		e.out.result, e.out.hasRes = ev("result"), true
	case "refresh":
		e.out.refresh = append(e.out.refresh, str(op["refresh"]))
	case "stream_insert":
		rows := ev("rows")
		e.streamOp(str(op["stream_insert"]), map[string]any{"op": "insert", "rows": rows})
	case "stream_delete":
		k := ev("key")
		e.streamOp(str(op["stream_delete"]), map[string]any{"op": "delete", "keys": []any{k}})
	case "track":
		topic, key, meta := ev("track"), ev("key"), ev("meta")
		e.out.track = append(e.out.track, map[string]any{"topic": text(topic), "key": text(key), "meta": meta})
	case "if":
		c := ev("if")
		if err != nil {
			return true, err
		}
		branch := "else"
		if truthy(c) {
			branch = "then"
		}
		var ops []conformance.Op
		for _, s := range asList(op[branch]) {
			ops = append(ops, s.(map[string]any))
		}
		for _, o := range ops {
			if stop, err := e.op(o); err != nil || stop {
				return stop, err
			}
		}
	case "redirect":
		e.out.redirect = text(ev("redirect"))
		return true, err
	case "refuse":
		e.out.refuse = map[string]any{"code": str(op["refuse"]), "message": str(op["message"])}
		return true, nil
	case "respond":
		r, _ := op["respond"].(map[string]any)
		res := map[string]any{}
		if s, ok := r["status"].(float64); ok {
			res["status"] = int(s)
		}
		if j, ok := r["json"]; ok {
			v, err2 := e.eval(j)
			if err2 != nil {
				return true, err2
			}
			b, _ := json.Marshal(v)
			res["body"] = map[string]any{"kind": "json", "data": json.RawMessage(b)}
		}
		if t, ok := r["text"]; ok {
			v, err2 := e.eval(t)
			if err2 != nil {
				return true, err2
			}
			res["body"] = map[string]any{"kind": "text", "data": text(v)}
		}
		if hs, ok := r["headers"].(map[string]any); ok {
			out := map[string]any{}
			for k, x := range hs {
				v, err2 := e.eval(x)
				if err2 != nil {
					return true, err2
				}
				out[k] = text(v)
			}
			res["headers"] = out
		}
		e.out.respond = res
		return true, nil
	case "stream", "echo": // refstream.go
		return true, e.streamed(name, op)
	case "enqueue": // refjobs.go
		return false, e.enqueueOp(op)
	case "cancel_job": // refjobs.go
		return false, e.cancelJobOp(op)
	case "permanent": // refjobs.go
		return true, &host.Error{Code: "job_permanent", Message: str(op["permanent"])}
	case "read_uploads":
		v, err2 := e.readUploads(str(op["read_uploads"]))
		if err2 != nil {
			return true, err2
		}
		e.state[str(op["into"])] = v
	default:
		return true, fmt.Errorf("an operation the reference host doesn't know: %v", op)
	}
	return false, err
}

func (e *env) session(member string) map[string]any {
	if e.out.session == nil {
		e.out.session = map[string]any{}
	}
	if member == "" {
		return e.out.session
	}
	m, _ := e.out.session[member].(map[string]any)
	if m == nil {
		m = map[string]any{}
		e.out.session[member] = m
	}
	return m
}

func (e *env) streamOp(field string, op map[string]any) {
	if e.out.streams == nil {
		e.out.streams = map[string][]map[string]any{}
	}
	e.out.streams[field] = append(e.out.streams[field], op)
}

// readUploads reads every file of the event's upload field, over
// read_upload: "name:size:contents" each, joined by ";".
func (e *env) readUploads(field string) (string, error) {
	entries, _ := e.uploads[field].([]any)
	var parts []string
	for _, x := range entries {
		en, _ := x.(map[string]any)
		var data []byte
		for off := 0; ; {
			var r struct {
				Data string `json:"data"`
				EOF  bool   `json:"eof"`
			}
			if err := e.h.engine().Call(e.ctx, "read_upload", map[string]any{"ref": en["ref"], "offset": off}, &r); err != nil {
				return "", err
			}
			b, err := base64.StdEncoding.DecodeString(r.Data)
			if err != nil {
				return "", err
			}
			data = append(data, b...)
			off += len(b)
			if r.EOF {
				break
			}
		}
		parts = append(parts, fmt.Sprintf("%s:%d:%s", text(en["name"]), len(data), data))
	}
	return strings.Join(parts, ";"), nil
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// visitor is the call's visitor: its id, its session's values as the
// call's writes leave them, its user.
func (e *env) visitor() (id string, values map[string]any, user map[string]any) {
	v, _ := e.p["visitor"].(map[string]any)
	id = str(v["id"])
	values = map[string]any{}
	if vals, ok := v["values"].(map[string]any); ok {
		for k, x := range vals {
			values[k] = x
		}
	}
	if s, ok := e.out.session["set"].(map[string]any); ok {
		for k, x := range s {
			values[k] = x
		}
	}
	if d, ok := e.out.session["delete"].([]string); ok {
		for _, k := range d {
			delete(values, k)
		}
	}
	user, _ = v["user"].(map[string]any)
	return id, values, user
}

// eval computes an expression (conformance FORMAT.md, "Expressions").
func (e *env) eval(x any) (any, error) {
	m, ok := x.(map[string]any)
	if !ok {
		return clone(x), nil
	}
	if len(m) != 1 {
		return nil, fmt.Errorf("an expression has one key: %v", m)
	}
	var k string
	var a any
	for k, a = range m {
	}
	sub := func(y any) any {
		v, err := e.eval(y)
		if err != nil {
			panic(evalErr{err})
		}
		return v
	}
	switch k {
	case "lit":
		return clone(a), nil
	case "method", "header": // refstream.go
		return e.requestPart(k, str(a)), nil
	case "arg", "form":
		return e.args[str(a)], nil
	case "attempt":
		return e.p["attempt"], nil
	case "job_state": // refjobs.go
		return e.jobState(a)
	case "field":
		return e.state[str(a)], nil
	case "store":
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return clone(e.h.store[str(a)]), nil
	case "data":
		if s := str(a); s != "" {
			d, _ := e.data.(map[string]any)
			return d[s], nil
		}
		return e.data, nil
	case "param":
		ps, _ := e.p["params"].(map[string]any)
		return ps[str(a)], nil
	case "query":
		if e.req == nil {
			u, err := url.Parse(str(e.p["url"]))
			if err != nil || !u.Query().Has(str(a)) {
				return nil, nil
			}
			return u.Query().Get(str(a)), nil
		}
		q, _ := e.p["query"].(map[string]any)
		if vs := asList(q[str(a)]); len(vs) > 0 {
			return vs[0], nil
		}
		return nil, nil
	case "body":
		b, _ := e.p["body"].(map[string]any)
		var data any = b["data"]
		if s := str(a); s != "" {
			d, _ := data.(map[string]any)
			return d[s], nil
		}
		return data, nil
	case "session":
		_, vals, _ := e.visitor()
		return vals[str(a)], nil
	case "visitor_id":
		id, _, _ := e.visitor()
		return id, nil
	case "user":
		_, _, u := e.visitor()
		if u == nil {
			return nil, nil
		}
		rec, _ := u["record"].(map[string]any)
		if s := str(a); s != "" {
			return rec[s], nil
		}
		return u["id"], nil
	case "config":
		parts := strings.Split(str(a), ".")
		var cur any = e.h.conf()
		for _, p := range parts {
			cm, _ := cur.(map[string]any)
			cur = cm[p]
		}
		return cur, nil
	}
	var out any
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				if ee, ok := r.(evalErr); ok {
					err = ee.err
					return
				}
				panic(r)
			}
		}()
		switch k {
		case "url":
			out = e.link(a.(map[string]any), sub)
		case "concat":
			var b strings.Builder
			for _, y := range asList(a) {
				b.WriteString(text(sub(y)))
			}
			out = b.String()
		case "add":
			l := asList(a)
			var s float64
			for _, y := range l {
				s += num(sub(y))
			}
			out = s
		case "eq":
			l := asList(a)
			out = len(l) == 2 && reflect.DeepEqual(sub(l[0]), sub(l[1]))
		case "or":
			out = nil
			for _, y := range asList(a) {
				if out = sub(y); truthy(out) {
					break
				}
			}
		case "not":
			out = !truthy(sub(a))
		case "len":
			switch v := sub(a).(type) {
			case string:
				out = float64(len([]rune(v)))
			case []any:
				out = float64(len(v))
			case map[string]any:
				out = float64(len(v))
			default:
				out = 0.0
			}
		case "obj":
			om := map[string]any{}
			for kk, y := range a.(map[string]any) {
				om[kk] = sub(y)
			}
			out = om
		case "list":
			var ol []any
			for _, y := range asList(a) {
				ol = append(ol, sub(y))
			}
			if ol == nil {
				ol = []any{}
			}
			out = ol
		case "append":
			l := asList(a)
			base := asList(sub(l[0]))
			out = append(append([]any{}, base...), sub(l[1]))
		default:
			err = fmt.Errorf("an expression the reference host doesn't know: %v", m)
		}
	}()
	return out, err
}

type evalErr struct{ err error }

// text is a value as a template shows it, and as concat joins it.
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// convert is an argument as a parameter of the kind takes it.
func convert(v any, kind string) (any, error) {
	bad := fmt.Errorf("%s isn't a %s", js(v), kind)
	switch kind {
	case "int":
		switch x := v.(type) {
		case float64:
			if x != math.Trunc(x) {
				return nil, bad
			}
			return x, nil
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
			if err != nil {
				return nil, bad
			}
			return float64(n), nil
		}
		return nil, bad
	case "float":
		switch x := v.(type) {
		case float64:
			return x, nil
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if err != nil {
				return nil, bad
			}
			return f, nil
		}
		return nil, bad
	case "string":
		if s, ok := v.(string); ok {
			return s, nil
		}
		return nil, bad
	case "bool":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			b, err := strconv.ParseBool(x)
			if err != nil {
				return nil, bad
			}
			return b, nil
		}
		return nil, bad
	}
	return v, nil
}

// sortedKeys is m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// link is the {"url": {name, args, query}} expression: the route's URL as
// an SDK's reverse writes it (host.LinkURL over the app's route names, the
// call's base in front).
func (e *env) link(a map[string]any, sub func(any) any) string {
	var paths []string
	named, declared := map[string]string{}, map[string]bool{}
	for _, p := range e.h.app.Pages {
		paths = append(paths, p.Path)
		if p.Route != "" {
			named[p.Route], declared[p.Path] = p.Path, true
		}
	}
	for _, ep := range e.h.app.Endpoints {
		paths = append(paths, ep.Path)
	}
	for p, n := range host.DefaultRouteNames(paths) {
		if _, taken := named[n]; !taken && !declared[p] {
			named[n] = p
		}
	}
	var args []any
	for _, y := range asList(a["args"]) {
		args = append(args, sub(y))
	}
	q := map[string]any{}
	qm, _ := a["query"].(map[string]any)
	for k, y := range qm {
		q[k] = sub(y)
	}
	u, err := host.LinkURL(named[str(a["name"])], args, q)
	if err != nil {
		panic(evalErr{err})
	}
	return str(e.p["base"]) + u
}
