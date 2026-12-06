package conformance

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "github.com/glebarez/go-sqlite" // the app's SQLite file
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/conformance"
)

// The corpus app's database (writes.json): an SQLite file beside the app,
// created fresh and seeded in order, which the manifest declares as its
// [db] — what a host SDK does with its own database module.

// seedDB writes dir/app.db and runs the seed statements in order.
func seedDB(dir string, seed []string) error {
	p := filepath.Join(dir, "app.db")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		return fmt.Errorf("db: %v", err)
	}
	defer db.Close()
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			return fmt.Errorf("db: seed %q: %v", q, err)
		}
	}
	return nil
}

// sqlParams is the manifest's params for a query's or a write's SQL: the
// given sources, and {"field": name} for a placeholder the corpus leaves
// unnamed (the URL field of its name).
func sqlParams(sqlText string, write bool, given map[string]conformance.Source) (map[string]any, error) {
	parts, err := host.ParseSQL(sqlText)
	if write {
		parts, err = host.ParseWriteSQL(sqlText)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, part := range parts {
		name := part.Param
		if name == "" {
			continue
		}
		if _, ok := out[name]; ok {
			continue
		}
		s, ok := given[name]
		if !ok {
			out[name] = map[string]any{"field": name}
			continue
		}
		p := map[string]any{}
		switch {
		case s.Arg != nil:
			p["arg"] = *s.Arg
		case s.Form != "":
			p["form"] = s.Form
		case s.Field != "":
			p["field"] = s.Field
			if s.Default != nil {
				p["default"] = s.Default
			}
		case s.Visitor != "":
			p["visitor"] = s.Visitor
		case s.Config != "":
			p["config"] = s.Config
		}
		out[name] = p
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
