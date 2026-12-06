package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
)

// Engine-run writes (#251) end to end: the real command, a host over a real
// socket, a real SQLite file. A declared write takes its event with no host
// call — its parameters bound from the event's arguments and a submit's
// form — and its reread shows the new rows in the reply; an ownership test
// against the signed-out visitor's user.id matches nothing; an argument the
// event didn't send is refused; the manifest is refused for a SELECT or
// without a database, and ready fails with the driver's message for a
// wrong column.

func writesManifest(dir string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(writesManifestJSON), &m); err != nil {
		panic(err)
	}
	m["db"] = map[string]any{"dir": dir}
	m["config_file"] = filepath.Join(dir, "vuka.toml")
	return m
}

const boardIR = `{"s":["<main><ul class=\"orders\">","</ul><button","></button><button","></button><button","></button></main>"],"d":[
	{"t":"for","over":["orders"],"as":"o","tree":{"s":["<li>","|","|","</li>"],"d":[{"t":"v","p":["o","id"],"esc":"text"},{"t":"v","p":["o","total"],"esc":"text"},{"t":"v","p":["o","status"],"esc":"text"}]}},
	{"t":"send","event":"Archive","args":[{"lit":0}]},
	{"t":"send","event":"Mine","args":[{"lit":0}]},
	{"t":"send","event":"Add","args":[{"lit":0}]}]}`

var writesManifestJSON = `{"v":0,"name":"shop",
 "config":[{"section":"db","fields":{"url":"string","pool_size":"int","busy_timeout":"duration"},"defaults":{"pool_size":4,"busy_timeout":"5s"},"from":"vuka.db"}],
 "routes":[{"path":"/board","component":"Board"}],
 "components":[
  {"name":"Board","events":[],
   "state":{"status":{"kind":"string","url":"status"},"orders":{"kind":"any"}},
   "ir":` + boardIR + `,
   "reads":[{"name":"orders","sql":"select id, total, status from orders where status = :status order by id","into":"orders",
             "params":{"status":{"field":"status","default":"open"}},"where":"pages/board.vuka.html:5"}],
   "writes":[
    {"name":"Archive","sql":"update orders set status = 'done' where id = :id",
     "params":{"id":{"arg":0}},"reread":["orders"],"where":"pages/board.vuka.html:9"},
    {"name":"Mine","sql":"update orders set status = 'done' where id = :id and owner = :me",
     "params":{"id":{"arg":0},"me":{"visitor":"user.id"}},"reread":["orders"]},
    {"name":"Add","sql":"insert into orders (total, status, owner) values (:total, 'open', :me)",
     "params":{"total":{"form":"total"},"me":{"visitor":"id"}},"reread":["orders"]}],
   "mount":{"state":{"orders":[]}}}]}`

// newBoard writes the database (with an owner column) and vuka.toml into a
// new folder.
func newBoard(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkwrites")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	db, err := sql.Open("sqlite", filepath.Join(dir, "shop.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`create table orders (id integer primary key, total real not null, status text not null, owner text)`,
		`insert into orders (id, total, status, owner) values (1, 10.5, 'open', 'u1'), (2, 20, 'open', null)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "vuka.toml"), []byte("[db]\nurl = \"sqlite:///shop.db\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, db
}

func TestWrites(t *testing.T) {
	dir, db := newBoard(t)
	e := startReads(t, writesManifest(dir), db)
	if e.ready != nil {
		t.Fatalf("ready: %v", e.ready)
	}
	b := e.browser(t)

	t.Run("an event's write runs with no host call, its reread in the reply", func(t *testing.T) {
		ws, html := b.join("/board")
		if grabRe(t, ordersRe, html) != "<li>1|10.5|open</li><li>2|20|open</li>" {
			t.Fatalf("join: %s", html)
		}
		id := grabRe(t, idRe, html)
		r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Archive", "event": "click", "args": []any{2}})
		if r.Error != "" || len(r.Updates) != 1 || grabRe(t, ordersRe, r.Updates[0].HTML) != "<li>1|10.5|open</li>" {
			raw, _ := json.Marshal(r)
			t.Fatalf("Archive: %s", raw)
		}
		var status string
		if err := db.QueryRow(`select status from orders where id = 2`).Scan(&status); err != nil || status != "done" {
			t.Fatalf("the row: %q %v", status, err)
		}
		if n := e.h.calls(); n != 0 {
			t.Fatalf("a load, a join and a write made %d host calls: %v", n, e.h.counts)
		}
	})

	t.Run("ownership: a signed-out visitor's user.id binds NULL and matches nothing", func(t *testing.T) {
		ws, html := b.join("/board")
		id := grabRe(t, idRe, html)
		r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Mine", "event": "click", "args": []any{1}})
		if r.Error != "" {
			t.Fatalf("Mine: %v", r.Error)
		}
		var status string
		if err := db.QueryRow(`select status from orders where id = 1`).Scan(&status); err != nil || status != "open" {
			t.Fatalf("the row changed: %q %v", status, err)
		}
	})

	t.Run("a form's insert, its fields bound by name, the visitor its owner", func(t *testing.T) {
		ws, html := b.join("/board")
		id := grabRe(t, idRe, html)
		r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Add", "event": "click", "args": []any{map[string]any{"total": 30}}})
		if r.Error != "" || len(r.Updates) != 1 || !strings.Contains(grabRe(t, ordersRe, r.Updates[0].HTML), "|30|open</li>") {
			raw, _ := json.Marshal(r)
			t.Fatalf("Add: %s", raw)
		}
		var owner string
		if err := db.QueryRow(`select owner from orders where total = 30`).Scan(&owner); err != nil || owner == "" {
			t.Fatalf("the insert's owner: %q %v", owner, err)
		}
		if n := e.h.calls(); n != 0 {
			t.Fatalf("%d host calls: %v", n, e.h.counts)
		}
	})

	t.Run("an argument the event didn't send is refused", func(t *testing.T) {
		ws, html := b.join("/board")
		id := grabRe(t, idRe, html)
		r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Archive", "event": "click"})
		if r.Error == "" || !strings.Contains(r.Error, "argument 0") {
			raw, _ := json.Marshal(r)
			t.Fatalf("no args: %s", raw)
		}
	})
}

func TestWritesRefused(t *testing.T) {
	dir, db := newBoard(t)

	// no database declared: the manifest is refused
	var m map[string]any
	nodb := `{"v":0,"name":"shop",
	 "routes":[{"path":"/board","component":"Board"}],
	 "components":[{"name":"Board","events":[],"state":{},
	  "ir":{"s":["<button","></button>"],"d":[{"t":"send","event":"Zap"}]},
	  "writes":[{"name":"Zap","sql":"delete from orders"}]}]}`
	if err := json.Unmarshal([]byte(nodb), &m); err != nil {
		t.Fatal(err)
	}
	if e := startReads(t, m, db); e.ready == nil || !strings.Contains(e.ready.Error(), `declares no database ("db")`) {
		t.Fatalf("no db: %v", e.ready)
	}

	// a SELECT isn't a write
	m = writesManifest(dir)
	replaceWrites(t, m, `update orders set status = 'done' where id = :id"`, `select id from orders"`)
	if e := startReads(t, m, db); e.ready == nil || !strings.Contains(e.ready.Error(), "a write is an INSERT, UPDATE or DELETE") {
		t.Fatalf("a select: %v", e.ready)
	}

	// a wrong column fails ready with the driver's message and the place
	m = writesManifest(dir)
	replaceWrites(t, m, `update orders set status = 'done' where id = :id"`, `update orders set statsu = 'done' where id = :id"`)
	e := startReads(t, m, db)
	var he *host.Error
	if !errors.As(e.ready, &he) || !strings.Contains(he.Message, "the write Board.Archive (pages/board.vuka.html:9)") || !strings.Contains(he.Message, "statsu") {
		t.Fatalf("a wrong column: %v", e.ready)
	}
}

// replaceWrites rewrites the manifest's components JSON, old to new.
func replaceWrites(t *testing.T, m map[string]any, old, new string) {
	t.Helper()
	b, _ := json.Marshal(m["components"])
	if !bytes.Contains(b, []byte(old)) {
		t.Fatalf("no %q in %s", old, b)
	}
	var comps []any
	if err := json.Unmarshal(bytes.Replace(b, []byte(old), []byte(new), 1), &comps); err != nil {
		t.Fatal(err)
	}
	m["components"] = comps
}

// The same board against PostgreSQL and MySQL, each in a throwaway schema
// of the server VUKA_TEST_POSTGRES_URL / VUKA_TEST_MYSQL_URL names:
// skipped without.
func TestWritesServers(t *testing.T) {
	for _, tc := range []struct{ env, driver string }{{"VUKA_TEST_POSTGRES_URL", "pgx"}, {"VUKA_TEST_MYSQL_URL", "mysql"}} {
		t.Run(tc.driver, func(t *testing.T) {
			raw := os.Getenv(tc.env)
			if raw == "" {
				t.Skipf("no %s", tc.env)
			}
			schema := fmt.Sprintf("vkwrites%d", time.Now().UnixNano()%1e9)
			admin, url := serverDB(t, tc.driver, raw, schema)
			for _, q := range []string{
				`create table orders (id integer primary key, total float not null, status varchar(20) not null, owner varchar(40))`,
				`insert into orders (id, total, status, owner) values (1, 10.5, 'open', 'u1'), (2, 20, 'open', null)`,
			} {
				if _, err := admin.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			dir, db := newBoard(t)
			os.WriteFile(filepath.Join(dir, "vuka.toml"), []byte(fmt.Sprintf("[db]\nurl = %q\n", url)), 0o644)
			e := startReads(t, writesManifest(dir), db)
			if e.ready != nil {
				t.Fatalf("ready: %v", e.ready)
			}
			b := e.browser(t)
			ws, html := b.join("/board")
			id := grabRe(t, idRe, html)
			r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Archive", "event": "click", "args": []any{2}})
			if r.Error != "" || len(r.Updates) != 1 || grabRe(t, ordersRe, r.Updates[0].HTML) != "<li>1|10.5|open</li>" {
				raw, _ := json.Marshal(r)
				t.Fatalf("Archive: %s", raw)
			}
			var status string
			if err := admin.QueryRow(`select status from orders where id = 2`).Scan(&status); err != nil || status != "done" {
				t.Fatalf("the row: %q %v", status, err)
			}
			if n := e.h.calls(); n != 0 {
				t.Fatalf("%d host calls: %v", n, e.h.counts)
			}
		})
	}
}
