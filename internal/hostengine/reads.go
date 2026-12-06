package hostengine

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/config"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Engine-run reads (#203, vuka-lang/vuka docs/design/host-engine.md,
// "Engine-run reads"): a component's reads are queries the engine runs
// against the app's database on its own pool — the [db] section the host
// declares, resolved through the same layers the host's values are — to
// fill the instance's state before it renders. A read runs when its
// instance mounts, when a patch moves it to another URL of its route, and
// when a result names it in "reread"; a component's reads run together in
// one read-only transaction. A component declaring "mount" is mounted (and
// patched) by the engine alone: no host call for its page, and none for
// its unmount.
//
// At ready the engine opens the pool and prepares every read, so a wrong
// table or column fails ready with the driver's message and the read's
// place. The SQL is the app's own; its parameters are always bound, never
// spliced into it.

// MaxReadRows is the most rows one read takes: past it the read fails (a
// page lists its rows a page at a time, LIMIT :n).
const MaxReadRows = 10000

// reads is the app's database and its components' reads and writes.
type reads struct {
	db      *sql.DB
	wdb     *sql.DB // the writes' pool (writes.go): db, or SQLite's one writer; nil without writes
	dialect string  // sqlite, postgres, mysql
	where   string  // the database's URL, its password hidden
	comps   map[string]*readComp
}

type readComp struct {
	c      *host.Component
	reads  []*preparedRead
	byName map[string]*preparedRead
	writes map[string]*preparedWrite // by event name (writes.go)
}

type preparedRead struct {
	r     *host.Read
	query string   // the SQL with the driver's placeholders
	args  []string // the parameter each placeholder binds, in order
	cfg   map[string]any
}

// openReads opens the database m's reads run against, from the resolved
// configuration's [db], and prepares every read; nil when m declares none.
func openReads(ctx context.Context, m *host.Manifest, cfg map[string]any) (*reads, error) {
	if !m.HasReads() && !m.HasWrites() {
		return nil, nil
	}
	sec, _ := cfg[host.DBSection].(map[string]any)
	raw, _ := sec["url"].(string)
	base := ""
	if m.DB != nil {
		base = m.DB.Dir
	}
	if base == "" && m.ConfigFile != "" {
		base = dirOf(m.ConfigFile)
	}
	u, err := parseDBURL(raw, base)
	if err != nil {
		return nil, err
	}
	busy := 5 * time.Second
	if s, ok := number(sec["busy_timeout"]); ok && s > 0 {
		busy = time.Duration(s * float64(time.Second))
	}
	driver, dsn := u.driver(busy)
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("reads: [db] url %s: %v", u.redacted, err)
	}
	if n, ok := number(sec["pool_size"]); ok && n >= 1 {
		db.SetMaxOpenConns(int(n))
		db.SetMaxIdleConns(int(n))
	}
	db.SetConnMaxIdleTime(5 * time.Minute)
	rd := &reads{db: db, dialect: u.dialect, where: u.redacted, comps: map[string]*readComp{}}
	if m.HasWrites() {
		if u.dialect == "sqlite" {
			// the reads' pool is query-only; writes get SQLite's one
			// writer, as the store does: SQLite serialises writes anyway,
			// and the busy timeout waits out another process's
			wdb, err := sql.Open("sqlite", u.path+fmt.Sprintf("?_pragma=busy_timeout(%d)", busy.Milliseconds()))
			if err != nil {
				db.Close()
				return nil, fmt.Errorf("writes: [db] url %s: %v", u.redacted, err)
			}
			wdb.SetMaxOpenConns(1)
			rd.wdb = wdb
		} else {
			rd.wdb = db
		}
	}
	if err := rd.prepare(ctx, m); err != nil {
		rd.close()
		return nil, err
	}
	return rd, nil
}

// prepare binds every read to the dialect's placeholders, resolves its
// configuration parameters, and has the database prepare it.
func (rd *reads) prepare(ctx context.Context, m *host.Manifest) error {
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := rd.db.PingContext(pctx); err != nil {
		return fmt.Errorf("reads: connecting to [db] url %s: %v", rd.where, err)
	}
	var errs []error
	for _, c := range m.Components {
		if len(c.Reads) == 0 && len(c.Writes) == 0 {
			continue
		}
		rc := &readComp{c: c, byName: map[string]*preparedRead{}}
		for _, r := range c.Reads {
			pr := &preparedRead{r: r, cfg: map[string]any{}}
			pr.query, pr.args = formatSQL(r.Parts(), rd.dialect)
			for _, name := range r.Placeholders() {
				p := r.Params[name]
				if p.Config == "" {
					continue
				}
				v, ok, err := config.GetAs(p.Config, reflect.TypeFor[any]())
				switch {
				case err != nil:
					errs = append(errs, fmt.Errorf("%s: :%s: %v", readAt(c, r), name, err))
				case !ok:
					errs = append(errs, fmt.Errorf("%s: :%s binds the setting %s, which no layer sets", readAt(c, r), name, p.Config))
				default:
					pr.cfg[name] = jsonValue(v)
				}
			}
			if err := rd.check(pctx, pr); err != nil {
				errs = append(errs, fmt.Errorf("%s: %v", readAt(c, r), err))
				continue
			}
			rc.reads = append(rc.reads, pr)
			rc.byName[r.Name] = pr
		}
		rd.prepareWrites(pctx, rc, &errs) // writes.go
		rd.comps[c.Name] = rc
	}
	return errors.Join(errs...)
}

// check has the database compile a read without running it: PostgreSQL
// and MySQL prepare it on the server; SQLite's driver prepares lazily, so
// it compiles EXPLAIN of it, which returns the program and reads no row.
func (rd *reads) check(ctx context.Context, pr *preparedRead) error {
	if rd.dialect == "sqlite" {
		rows, err := rd.db.QueryContext(ctx, "EXPLAIN "+pr.query, make([]any, len(pr.args))...)
		if err != nil {
			return err
		}
		return rows.Close()
	}
	stmt, err := rd.db.PrepareContext(ctx, pr.query)
	if err != nil {
		return err
	}
	return stmt.Close()
}

// readAt names a read in errors: its component, its name and where the
// host declared it.
func readAt(c *host.Component, r *host.Read) string {
	s := "the read " + c.Name + "." + r.Name
	if r.Where != "" {
		s += " (" + r.Where + ")"
	}
	return s
}

func (rd *reads) close() {
	if rd != nil {
		if rd.wdb != nil && rd.wdb != rd.db {
			rd.wdb.Close()
		}
		rd.db.Close()
	}
}

// formatSQL is a read's SQL with the dialect's placeholders: PostgreSQL's
// $n, one per name; ? for the others, one per occurrence.
func formatSQL(parts []host.SQLPart, dialect string) (string, []string) {
	var b strings.Builder
	var args []string
	for _, p := range parts {
		if p.Param == "" {
			b.WriteString(p.Text)
			continue
		}
		if dialect == "postgres" {
			i := slices.Index(args, p.Param)
			if i < 0 {
				args = append(args, p.Param)
				i = len(args) - 1
			}
			b.WriteString("$" + strconv.Itoa(i+1))
			continue
		}
		args = append(args, p.Param)
		b.WriteString("?")
	}
	return b.String(), args
}

// run runs reads over st — its URL fields their parameters', with the
// visitor's — in one read-only transaction, and returns st with what they
// read.
func (rd *reads) run(ctx context.Context, rc *readComp, list []*preparedRead, st map[string]any, v *host.Visitor) (map[string]any, error) {
	if len(list) == 0 {
		out := maps.Clone(st)
		if out == nil {
			out = map[string]any{}
		}
		return out, nil
	}
	tx, err := rd.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("reads of %s: %w", rc.c.Name, err)
	}
	defer tx.Rollback()
	return rd.runIn(ctx, tx, rc, list, st, v)
}

// runIn is run within tx: a read-only transaction of its own, or a
// write's (writes.go), whose rereads see what it wrote.
func (rd *reads) runIn(ctx context.Context, tx *sql.Tx, rc *readComp, list []*preparedRead, st map[string]any, v *host.Visitor) (map[string]any, error) {
	out := maps.Clone(st)
	if out == nil {
		out = map[string]any{}
	}
	for _, pr := range list {
		args := make([]any, len(pr.args))
		for i, name := range pr.args {
			args[i] = pr.bind(name, st, v)
		}
		rows, err := query(ctx, tx, pr.query, args)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", readAt(rc.c, pr.r), err)
		}
		r := pr.r
		switch {
		case r.Into != "" && r.One:
			if len(rows) == 0 {
				out[r.Into] = nil
			} else {
				out[r.Into] = rows[0]
			}
		case r.Into != "":
			list := make([]any, len(rows))
			for i, row := range rows {
				list[i] = row
			}
			out[r.Into] = list
		default:
			if len(rows) == 0 {
				return nil, &readNotFound{comp: rc.c.Name, read: r.Name}
			}
			if err := fillColumns(rc.c, out, rows[0]); err != nil {
				return nil, fmt.Errorf("%s: %w", readAt(rc.c, r), err)
			}
		}
	}
	return out, nil
}

// query runs one read and takes its rows as objects, column by column.
func query(ctx context.Context, tx *sql.Tx, q string, args []any) ([]map[string]any, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if len(out) == MaxReadRows {
			return nil, fmt.Errorf("more than %d rows: list them a page at a time (LIMIT :n)", MaxReadRows)
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			row[c] = jsonColumn(vals[i])
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// jsonColumn is a column's value as the state holds it: numbers float64,
// text a string (a driver's bytes too, when they are UTF-8; base64
// otherwise), a time RFC 3339.
func jsonColumn(v any) any {
	switch x := v.(type) {
	case nil, string, bool, float64:
		return x
	case int64:
		return float64(x)
	case int32:
		return float64(x)
	case int:
		return float64(x)
	case uint64:
		return float64(x)
	case float32:
		return float64(x)
	case []byte:
		if utf8.Valid(x) {
			return string(x)
		}
		return base64.StdEncoding.EncodeToString(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	}
	if c, err := host.Canon(v); err == nil {
		return c
	}
	return fmt.Sprint(v)
}

// fillColumns sets the fields row's columns name, each converted to its
// field's kind; a column naming a URL-bound field leaves the URL's value.
func fillColumns(c *host.Component, st, row map[string]any) error {
	for _, col := range sortedKeys(row) {
		f, ok := c.State[col]
		if !ok {
			return fmt.Errorf("column %s: %s's state declares no field %s (select the columns the page shows, or read into a field)", col, c.Name, col)
		}
		if f.URL != "" {
			continue
		}
		v, err := toKind(row[col], f.Kind)
		if err != nil {
			return fmt.Errorf("column %s: %v", col, err)
		}
		st[col] = v
	}
	return nil
}

// toKind is a column's value as a field of kind k holds it: SQLite's and
// MySQL's 0 and 1 as a bool, a number's text as a number.
func toKind(v any, k host.Kind) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch k {
	case host.KindBool:
		switch x := v.(type) {
		case bool:
			return x, nil
		case float64:
			if x == 0 || x == 1 {
				return x == 1, nil
			}
		case string:
			if b, err := strconv.ParseBool(x); err == nil {
				return b, nil
			}
		}
	case host.KindInt, host.KindFloat:
		switch x := v.(type) {
		case float64:
			if k == host.KindFloat || x == math.Trunc(x) {
				return x, nil
			}
		case string:
			if f, err := strconv.ParseFloat(x, 64); err == nil && (k == host.KindFloat || f == math.Trunc(f)) {
				return f, nil
			}
		}
	case host.KindString, host.KindHTML:
		switch x := v.(type) {
		case string:
			return x, nil
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64), nil
		case bool:
			return strconv.FormatBool(x), nil
		}
	case host.KindAny:
		return v, nil
	default:
		return nil, fmt.Errorf("a %s field isn't read from a column", k)
	}
	return nil, fmt.Errorf("%v doesn't fit a field of kind %s", v, k)
}

// bind is a parameter's value: a URL field's (its default when the URL
// leaves it out), the visitor's, or the setting's.
func (pr *preparedRead) bind(name string, st map[string]any, v *host.Visitor) any {
	p := pr.r.Params[name]
	switch {
	case p.Field != "":
		x, ok := st[p.Field]
		if !ok || x == nil {
			x = p.Default
		}
		return sqlValue(x)
	case p.Visitor != "":
		if v == nil {
			return nil
		}
		switch p.Visitor {
		case "id":
			if v.ID == "" {
				return nil
			}
			return v.ID
		case "user.id":
			if v.User == nil {
				return nil
			}
			return v.User.ID
		}
		key, _ := strings.CutPrefix(p.Visitor, "values.")
		return sqlValue(v.Values[key])
	}
	return sqlValue(pr.cfg[name])
}

// sqlValue is a JSON value as a driver binds it: a whole number an
// int64, a list or an object its JSON text.
func sqlValue(v any) any {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case int64, int, string, bool, nil:
		return x
	case map[string]any, []any:
		return canonical(x)
	}
	return fmt.Sprint(v)
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

// readNotFound is a read without into finding no row: the page's 404.
type readNotFound struct{ comp, read string }

func (e *readNotFound) Error() string {
	return fmt.Sprintf("the read %s.%s found no row", e.comp, e.read)
}
func (e *readNotFound) StatusCode() int       { return http.StatusNotFound }
func (e *readNotFound) PublicMessage() string { return "not found" }

// readsBridge runs the reads of the components declaring them, between
// the tracker and the host: a mount's and a patch's before the host's
// call (or instead of it, for a component the engine mounts), a result's
// rereads after.
type readsBridge struct {
	hostproto.Bridge
	rd   *reads
	mine sync.Map // the sessions the engine mounted alone
}

func (b *readsBridge) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	rc := b.rd.comps[req.Component]
	if rc == nil {
		return b.Bridge.Mount(ctx, req)
	}
	st := withDefaults(rc.c.Mount, req.State)
	st, err := b.rd.run(ctx, rc, rc.reads, st, req.Visitor)
	if err != nil {
		return host.MountResult{}, err
	}
	if rc.c.Mount != nil {
		b.mine.Store(req.Session, true)
		return host.MountResult{State: st, Subscribe: slices.Clone(rc.c.Mount.Subscribe)}, nil
	}
	req.State = st
	return b.Bridge.Mount(ctx, req)
}

// withDefaults is st over the engine mount's state: the fields st lacks
// (its URL fields the URL left out, a fresh instance's every other) take
// the host's defaults.
func withDefaults(m *host.EngineMount, st map[string]any) map[string]any {
	out := maps.Clone(st)
	if out == nil {
		out = map[string]any{}
	}
	if m == nil {
		return out
	}
	for k, v := range m.State {
		if _, ok := out[k]; !ok {
			c, _ := host.Canon(v)
			out[k] = c
		}
	}
	return out
}

func (b *readsBridge) Unmount(ctx context.Context, req host.UnmountRequest) error {
	if _, ok := b.mine.LoadAndDelete(req.Session); ok {
		return nil // the host never mounted it
	}
	return b.Bridge.Unmount(ctx, req)
}

// Update binds a patch's URL into the reads: they run again over the new
// state, then the host adjusts it — or, for a component the engine
// mounts, the engine alone.
func (b *readsBridge) Update(ctx context.Context, req host.UpdateRequest) (host.StateResult, error) {
	rc := b.rd.comps[req.Component]
	if rc == nil {
		return b.Bridge.Update(ctx, req)
	}
	st := withDefaults(rc.c.Mount, req.State)
	st, err := b.rd.run(ctx, rc, rc.reads, st, req.Visitor)
	if err != nil {
		return host.StateResult{}, err
	}
	if rc.c.Mount != nil {
		return host.StateResult{State: st}, nil
	}
	req.State = st
	res, err := b.Bridge.Update(ctx, req)
	return b.reread(ctx, req.Component, res, err, req.State, req.Visitor)
}

func (b *readsBridge) Event(ctx context.Context, req host.EventRequest) (host.StateResult, error) {
	// a declared write takes its event in the host's place (writes.go)
	if rc := b.rd.comps[req.Component]; rc != nil {
		if pw := rc.writes[req.Event]; pw != nil {
			st, err := b.rd.write(ctx, rc, pw, req)
			if err != nil {
				return host.StateResult{}, err
			}
			return host.StateResult{State: st}, nil
		}
	}
	res, err := b.Bridge.Event(ctx, req)
	return b.reread(ctx, req.Component, res, err, req.State, req.Visitor)
}

func (b *readsBridge) Info(ctx context.Context, req host.InfoRequest) (host.StateResult, error) {
	res, err := b.Bridge.Info(ctx, req)
	return b.reread(ctx, req.Component, res, err, req.State, req.Visitor)
}

func (b *readsBridge) Change(ctx context.Context, req host.ChangeRequest) (host.StateResult, error) {
	res, err := b.Bridge.Change(ctx, req)
	return b.reread(ctx, req.Component, res, err, req.State, nil)
}

// reread runs the reads a result names over its state, before the render
// after the call: what an event that wrote changed is read again.
func (b *readsBridge) reread(ctx context.Context, comp string, res host.StateResult, err error, sent map[string]any, v *host.Visitor) (host.StateResult, error) {
	if err != nil || len(res.Reread) == 0 {
		return res, err
	}
	rc := b.rd.comps[comp]
	if rc == nil {
		return host.StateResult{}, &host.Error{Code: "bad_result", Message: fmt.Sprintf("%s's result rereads %s, and %s declares no reads", comp, strings.Join(res.Reread, ", "), comp)}
	}
	var list []*preparedRead
	for _, name := range res.Reread {
		pr := rc.byName[name]
		if pr == nil {
			return host.StateResult{}, &host.Error{Code: "bad_result", Message: fmt.Sprintf("%s's result rereads %q, a read it doesn't declare%s", comp, name, nearest(name, sortedKeys(rc.byName)))}
		}
		if !slices.Contains(list, pr) {
			list = append(list, pr)
		}
	}
	st := res.State
	if st == nil {
		st = sent
	}
	st, err = b.rd.run(ctx, rc, list, withDefaults(rc.c.Mount, st), v)
	if err != nil {
		return host.StateResult{}, err
	}
	res.State, res.Reread = st, nil
	return res, nil
}

// nearest is ", did you mean x?" for the closest of have, when one is.
func nearest(name string, have []string) string {
	best, bestD := "", len(name)/2+1
	for _, h := range have {
		if d := levenshtein(strings.ToLower(name), strings.ToLower(h)); d < bestD {
			best, bestD = h, d
		}
	}
	if best == "" {
		return ""
	}
	return ", did you mean " + best + "?"
}

func levenshtein(a, b string) int {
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
