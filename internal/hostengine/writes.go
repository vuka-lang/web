package hostengine

import (
	"context"
	"fmt"
	"reflect"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/config"
)

// Engine-run writes (#251, vuka-lang/vuka docs/design/host-engine.md,
// "Engine-run writes"): a component's writes are declared mutations the
// engine runs against the app's database when their events fire — the
// "archive this row", "increment this counter", "insert this form" class —
// with no host call. A write is one INSERT, UPDATE or DELETE prepared from
// the manifest at ready, so runtime carries the event's arguments, never
// SQL text; its parameters bind from the event's arguments, a submit's
// form, a URL-bound field, the visitor or the configuration. A signed-out
// visitor's user.id binds NULL, so an ownership test in the WHERE clause
// matches nothing. The statement and the reads its "reread" names run in
// one read-write transaction, committed only when all succeed: the
// event's reply renders the new rows.
//
// The route's gate and its event rate limit run before the engine looks
// at the write, exactly where they run for a host's events (engine.go:
// limitedBridge and visitorBridge wrap readsBridge).

// preparedWrite is a write bound to the dialect, its configuration
// parameters resolved and its rereads looked up, at ready.
type preparedWrite struct {
	w       *host.Write
	query   string   // the SQL with the driver's placeholders
	args    []string // the parameter each placeholder binds, in order
	cfg     map[string]any
	rereads []*preparedRead
}

// prepareWrites prepares rc's component's writes, as prepare does its
// reads: each compiled by the database without running, a failure naming
// the write and its place.
func (rd *reads) prepareWrites(ctx context.Context, rc *readComp, errs *[]error) {
	c := rc.c
	if len(c.Writes) == 0 {
		return
	}
	rc.writes = map[string]*preparedWrite{}
	for _, w := range c.Writes {
		pw := &preparedWrite{w: w, cfg: map[string]any{}}
		pw.query, pw.args = formatSQL(w.Parts(), rd.dialect)
		for _, name := range w.Placeholders() {
			p := w.Params[name]
			if p.Config == "" {
				continue
			}
			v, ok, err := config.GetAs(p.Config, reflect.TypeFor[any]())
			switch {
			case err != nil:
				*errs = append(*errs, fmt.Errorf("%s: :%s: %v", writeAt(c, w), name, err))
			case !ok:
				*errs = append(*errs, fmt.Errorf("%s: :%s binds the setting %s, which no layer sets", writeAt(c, w), name, p.Config))
			default:
				pw.cfg[name] = jsonValue(v)
			}
		}
		if err := rd.checkWrite(ctx, pw); err != nil {
			*errs = append(*errs, fmt.Errorf("%s: %v", writeAt(c, w), err))
			continue
		}
		broken := false
		for _, name := range w.Reread {
			pr := rc.byName[name]
			if pr == nil {
				broken = true // its read failed to prepare; errs has it
				break
			}
			pw.rereads = append(pw.rereads, pr)
		}
		if broken {
			continue
		}
		rc.writes[w.Name] = pw
	}
}

// checkWrite has the database compile a write without running it, as
// check does a read — on the writes' pool, whose SQLite connection may
// write (EXPLAIN compiles the statement and runs nothing).
func (rd *reads) checkWrite(ctx context.Context, pw *preparedWrite) error {
	if rd.dialect == "sqlite" {
		rows, err := rd.wdb.QueryContext(ctx, "EXPLAIN "+pw.query, make([]any, len(pw.args))...)
		if err != nil {
			return err
		}
		return rows.Close()
	}
	stmt, err := rd.wdb.PrepareContext(ctx, pw.query)
	if err != nil {
		return err
	}
	return stmt.Close()
}

// writeAt names a write in errors: its component, its name and where the
// host declared it.
func writeAt(c *host.Component, w *host.Write) string {
	s := "the write " + c.Name + "." + w.Name
	if w.Where != "" {
		s += " (" + w.Where + ")"
	}
	return s
}

// write runs pw for its event: the statement, then its rereads, in one
// read-write transaction, and returns the instance's state with what the
// rereads read. A lone statement is the database's own atomicity; a
// failing reread rolls the write back.
func (rd *reads) write(ctx context.Context, rc *readComp, pw *preparedWrite, req host.EventRequest) (map[string]any, error) {
	st := withDefaults(rc.c.Mount, req.State)
	args := make([]any, len(pw.args))
	for i, name := range pw.args {
		v, err := pw.bind(name, req, st)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	tx, err := rd.wdb.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", writeAt(rc.c, pw.w), err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, pw.query, args...); err != nil {
		return nil, fmt.Errorf("%s: %w", writeAt(rc.c, pw.w), err)
	}
	out, err := rd.runIn(ctx, tx, rc, pw.rereads, st, req.Visitor)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("%s: %w", writeAt(rc.c, pw.w), err)
	}
	return out, nil
}

// bind is a write parameter's value: the event's argument at a position,
// a member of the submit's form, or — as a read's — a URL field's, the
// visitor's or a setting's.
func (pw *preparedWrite) bind(name string, req host.EventRequest, st map[string]any) (any, error) {
	p := pw.w.Params[name]
	switch {
	case p.Arg != nil:
		if *p.Arg >= len(req.Args) {
			return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s binds :%s from argument %d, and the event sent %d", pw.w.Name, name, *p.Arg, len(req.Args))}
		}
		return sqlValue(req.Args[*p.Arg]), nil
	case p.Form != "":
		if len(req.Args) == 0 {
			return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s binds :%s from the form's %s, and the event sent no form", pw.w.Name, name, p.Form)}
		}
		form, ok := req.Args[0].(map[string]any)
		if !ok {
			return nil, &host.Error{Code: "bad_args", Message: fmt.Sprintf("%s binds :%s from the form's %s, and the event's argument isn't a form", pw.w.Name, name, p.Form)}
		}
		return sqlValue(form[p.Form]), nil
	case p.Field != "":
		x, ok := st[p.Field]
		if !ok || x == nil {
			x = p.Default
		}
		return sqlValue(x), nil
	case p.Visitor != "":
		v := req.Visitor
		if v == nil {
			return nil, nil
		}
		switch p.Visitor {
		case "id":
			if v.ID == "" {
				return nil, nil
			}
			return v.ID, nil
		case "user.id":
			if v.User == nil {
				return nil, nil
			}
			return v.User.ID, nil
		}
		key, _ := cutValues(p.Visitor)
		return sqlValue(v.Values[key]), nil
	}
	return sqlValue(pw.cfg[name]), nil
}

func cutValues(p string) (string, bool) {
	const pre = "values."
	if len(p) > len(pre) && p[:len(pre)] == pre {
		return p[len(pre):], true
	}
	return "", false
}
