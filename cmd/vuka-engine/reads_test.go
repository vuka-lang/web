package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	_ "github.com/glebarez/go-sqlite"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Engine-run reads (#203) end to end: the real command, a host over a real
// socket, a real SQLite file. A page whose mount is declared serves its
// rows with no host call; its URL binds the reads' parameters; a write
// event naming a read in "reread" shows the new rows in its reply; a
// cached page with reads keeps them; a page the host mounts gets the rows
// before its mount runs; the manifest is refused without a database, and
// ready fails with the driver's message for a wrong column.

func readsManifest(dir string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(readsManifestJSON), &m); err != nil {
		panic(err)
	}
	m["db"] = map[string]any{"dir": dir}
	m["config_file"] = filepath.Join(dir, "vuka.toml")
	return m
}

const ordersIR = `{"s":["<main><h1>","</h1><ul class=\"orders\">","</ul><button","></button></main>"],"d":[
	{"t":"v","p":["title"],"esc":"text"},
	{"t":"for","over":["orders"],"as":"o","tree":{"s":["<li>","|","|","</li>"],"d":[{"t":"v","p":["o","id"],"esc":"text"},{"t":"v","p":["o","total"],"esc":"text"},{"t":"v","p":["o","status"],"esc":"text"}]}},
	{"t":"send","event":"Ship"}]}`

var readsManifestJSON = `{"v":0,"name":"shop",
 "config":[{"section":"db","fields":{"url":"string","pool_size":"int","busy_timeout":"duration"},"defaults":{"pool_size":4,"busy_timeout":"5s"},"from":"vuka.db"}],
 "routes":[
  {"path":"/orders","component":"Orders"},
  {"path":"/cached","component":"Orders","cache":{"ttl":60,"tags":["orders"]}},
  {"path":"/orders/{id}","component":"Order"},
  {"path":"/who","component":"Who","cache":{"ttl":60}},
  {"path":"/hosted","component":"Hosted"}],
 "components":[
  {"name":"Orders","events":["Ship"],
   "state":{"status":{"kind":"string","url":"status"},"orders":{"kind":"any"},"title":{"kind":"string"}},
   "ir":` + ordersIR + `,
   "reads":[{"name":"orders","sql":"select id, total, status from orders where status = :status order by id","into":"orders",
             "params":{"status":{"field":"status","default":"open"}},"where":"pages/orders.vuka.html:5"}],
   "mount":{"state":{"orders":[],"title":"Orders"},"subscribe":["orders"]}},
  {"name":"Order","events":[],
   "state":{"id":{"kind":"int","url":"id"},"total":{"kind":"float"},"status":{"kind":"string"},"paid":{"kind":"bool"}},
   "ir":{"s":["<p class=\"order\">","|","|","|","</p>"],"d":[{"t":"v","p":["id"],"esc":"text"},{"t":"v","p":["total"],"esc":"text"},{"t":"v","p":["status"],"esc":"text"},{"t":"v","p":["paid"],"esc":"text"}]},
   "reads":[{"name":"load","sql":"select id, total, status, paid from orders where id = :id","params":{"id":{"field":"id"}},"one":true,"where":"pages/order.vuka.html:4"}],
   "mount":{"state":{"total":0,"status":"","paid":false}}},
  {"name":"Who","events":[],
   "state":{"who":{"kind":"string"}},
   "ir":{"s":["<p class=\"who\">","</p>"],"d":[{"t":"v","p":["who"],"esc":"text"}]},
   "reads":[{"name":"who","sql":"select :me as who","params":{"me":{"visitor":"id"}},"one":true}],
   "mount":{"state":{"who":""}}},
  {"name":"Hosted","events":[],
   "state":{"orders":{"kind":"any"},"n":{"kind":"int"}},
   "ir":{"s":["<p class=\"n\">","</p>"],"d":[{"t":"v","p":["n"],"esc":"text"}]},
   "reads":[{"name":"orders","sql":"select id from orders","into":"orders"}]}]}`

// readsHost is the host: it counts every call, writes the database in
// Ship, and mounts Hosted itself from the rows the engine read.
type readsHost struct {
	db     *sql.DB
	mu     sync.Mutex
	counts map[string]int
}

func (h *readsHost) note(what string) {
	h.mu.Lock()
	h.counts[what]++
	h.mu.Unlock()
}

func (h *readsHost) calls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.counts {
		n += c
	}
	return n
}

func (h *readsHost) count(what string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.counts[what]
}

func (h *readsHost) Mount(_ context.Context, req host.MountRequest) (host.MountResult, error) {
	h.note("mount " + req.Component)
	rows, _ := req.State["orders"].([]any)
	return host.MountResult{State: map[string]any{"orders": req.State["orders"], "n": len(rows)}}, nil
}

func (h *readsHost) Event(_ context.Context, req host.EventRequest) (host.StateResult, error) {
	h.note("event " + req.Event)
	if _, err := h.db.Exec(`update orders set status = 'shipped' where id = (select min(id) from orders where status = 'open')`); err != nil {
		return host.StateResult{}, err
	}
	return host.StateResult{State: req.State, Reread: []string{"orders"}}, nil
}

func (h *readsHost) Info(_ context.Context, req host.InfoRequest) (host.StateResult, error) {
	h.note("info " + req.Topic)
	return host.StateResult{State: req.State}, nil
}

func (h *readsHost) Update(_ context.Context, req host.UpdateRequest) (host.StateResult, error) {
	h.note("update " + req.Component)
	return host.StateResult{State: req.State}, nil
}

func (h *readsHost) Unmount(_ context.Context, req host.UnmountRequest) error {
	h.note("unmount " + req.Component)
	return nil
}

// newShop writes the database and vuka.toml into a new folder.
func newShop(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkreads")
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
		`create table orders (id integer primary key, total real not null, status text not null, paid integer not null default 0)`,
		`insert into orders (id, total, status, paid) values (1, 10.5, 'open', 0), (2, 20, 'open', 1), (3, 30, 'shipped', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// a relative path: read from the manifest's db dir, as the host reads it
	if err := os.WriteFile(filepath.Join(dir, "vuka.toml"), []byte("[db]\nurl = \"sqlite:///shop.db\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, db
}

type readsEngine struct {
	base  string
	h     *readsHost
	hc    *hostproto.Conn
	ready error
}

// startReads runs the command against a readsHost with the manifest m.
func startReads(t *testing.T, m map[string]any, db *sql.DB, args ...string) *readsEngine {
	t.Helper()
	dir, err := os.MkdirTemp("", "vkrs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	cmd := engineCmd(t, append([]string{"--host-sock", sock, "--addr", "127.0.0.1:0"}, args...)...)
	cmd.Dir = dir // relative paths are the manifest's, never the working directory's
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	nc, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	e := &readsEngine{h: &readsHost{db: db, counts: map[string]int{}}}
	e.hc = hostproto.New(nc, hostproto.Serve(e.h))
	t.Cleanup(func() { e.hc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var res struct {
		Addr string   `json:"addr"`
		Caps []string `json:"caps"`
	}
	e.ready = e.hc.Call(ctx, "ready", map[string]any{"manifest": m, "caps": []string{"config", "session", "update", "cache"}}, &res)
	e.base = "http://" + res.Addr
	return e
}

type readsBrowser struct {
	t    *testing.T
	base string
	c    *http.Client
}

func (e *readsEngine) browser(t *testing.T) *readsBrowser {
	jar, _ := cookiejar.New(nil)
	return &readsBrowser{t: t, base: e.base, c: &http.Client{Jar: jar}}
}

func (b *readsBrowser) get(path string) (int, string) {
	b.t.Helper()
	res, err := b.c.Get(b.base + path)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

var readsTokenRe = regexp.MustCompile(`data-vk-token="([^"]+)"`)

// join loads path and joins its live socket.
func (b *readsBrowser) join(path string) (*websocket.Conn, string) {
	b.t.Helper()
	code, html := b.get(path)
	m := readsTokenRe.FindStringSubmatch(html)
	if code != 200 || m == nil {
		b.t.Fatalf("%s: %d %s", path, code, html)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u, _ := http.NewRequest("GET", b.base, nil)
	hdr := http.Header{"Origin": {b.base}}
	for _, c := range b.c.Jar.Cookies(u.URL) {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(b.base, "http")+"/_vuka/live?t="+m[1], &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { ws.CloseNow() })
	r := b.call(ws, map[string]any{"type": "join", "ref": 1})
	if r.Type != live.Render {
		b.t.Fatalf("join: %+v", r)
	}
	return ws, r.HTML
}

func (b *readsBrowser) call(ws *websocket.Conn, m map[string]any) live.ServerMessage {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, _ := json.Marshal(m)
	if err := ws.Write(ctx, websocket.MessageText, raw); err != nil {
		b.t.Fatal(err)
	}
	_, reply, err := ws.Read(ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	var r live.ServerMessage
	if err := json.Unmarshal(reply, &r); err != nil {
		b.t.Fatal(err)
	}
	return r
}

var (
	ordersRe = regexp.MustCompile(`<ul class="orders">(.*?)</ul>`)
	orderRe  = regexp.MustCompile(`class="order">(.*?)</p>`)
	idRe     = regexp.MustCompile(`data-vk-id="(c\d+)"`)
)

func grabRe(t *testing.T, re *regexp.Regexp, html string) string {
	t.Helper()
	m := re.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no %s in %s", re, html)
	}
	return m[1]
}

func TestReads(t *testing.T) {
	dir, db := newShop(t)
	e := startReads(t, readsManifest(dir), db)
	if e.ready != nil {
		t.Fatalf("ready: %v", e.ready)
	}
	b := e.browser(t)

	t.Run("list page: zero host calls", func(t *testing.T) {
		code, html := b.get("/orders")
		if code != 200 || grabRe(t, ordersRe, html) != "<li>1|10.5|open</li><li>2|20|open</li>" || !strings.Contains(html, "<h1>Orders</h1>") {
			t.Fatalf("%d %s", code, html)
		}
		// the URL binds the read's parameter
		if _, html := b.get("/orders?status=shipped"); grabRe(t, ordersRe, html) != "<li>3|30|shipped</li>" {
			t.Fatalf("status=shipped: %s", html)
		}
		ws, html := b.join("/orders")
		if grabRe(t, ordersRe, html) != "<li>1|10.5|open</li><li>2|20|open</li>" {
			t.Fatalf("join: %s", html)
		}
		ws.Close(websocket.StatusNormalClosure, "")
		time.Sleep(200 * time.Millisecond)
		if n := e.h.calls(); n != 0 {
			t.Fatalf("loads, a join and an unmount made %d host calls: %v", n, e.h.counts)
		}
	})

	t.Run("detail page: columns fill fields, no row is a 404", func(t *testing.T) {
		code, html := b.get("/orders/2")
		if code != 200 || grabRe(t, orderRe, html) != "2|20|open|true" {
			t.Fatalf("%d %s", code, html)
		}
		if code, _ := b.get("/orders/99"); code != http.StatusNotFound {
			t.Fatalf("no row: %d", code)
		}
		if n := e.h.calls(); n != 0 {
			t.Fatalf("%d host calls: %v", n, e.h.counts)
		}
		// a patch to another order of the route reads again, with no host call
		ws, _ := b.join("/orders/1")
		r := b.call(ws, map[string]any{"type": "navigate", "ref": 2, "url": "/orders/3", "patch": true})
		raw, _ := json.Marshal(r)
		if r.Error != "" || !strings.Contains(string(raw), `3|30|shipped|true`) {
			t.Fatalf("the patch: %s", raw)
		}
		if n := e.h.calls(); n != 0 {
			t.Fatalf("a patch made %d host calls: %v", n, e.h.counts)
		}
	})

	t.Run("a write event rereads", func(t *testing.T) {
		ws, html := b.join("/orders")
		r := b.call(ws, map[string]any{"type": "event", "ref": 2, "target": grabRe(t, idRe, html) + ":Ship", "event": "click"})
		if r.Error != "" || len(r.Updates) != 1 || grabRe(t, ordersRe, r.Updates[0].HTML) != "<li>2|20|open</li>" {
			t.Fatalf("Ship: %+v", r)
		}
		if e.h.count("event Ship") != 1 || e.h.count("mount Orders") != 0 {
			t.Fatalf("%v", e.h.counts)
		}
	})

	t.Run("page cache: the reads are kept with the mount", func(t *testing.T) {
		_, first := b.get("/cached")
		if _, err := db.Exec(`update orders set total = 99 where id = 2`); err != nil {
			t.Fatal(err)
		}
		_, again := b.get("/cached")
		if grabRe(t, ordersRe, first) != grabRe(t, ordersRe, again) || strings.Contains(grabRe(t, ordersRe, again), "99") {
			t.Fatalf("a cached load read again:\n%s\n%s", first, again)
		}
		// a publish on the tag drops the entry; the next load reads
		if err := e.hc.Call(context.Background(), "publish", map[string]any{"topic": "orders", "data": nil}, nil); err != nil {
			t.Fatal(err)
		}
		if _, html := b.get("/cached"); grabRe(t, ordersRe, html) != "<li>2|99|open</li>" {
			t.Fatalf("after the publish: %s", html)
		}
	})

	t.Run("visitor parameters: kept per visitor", func(t *testing.T) {
		b.get("/orders") // the session's cookie
		other := e.browser(t)
		other.get("/orders")
		_, w1 := b.get("/who")
		_, w2 := other.get("/who")
		_, w1again := b.get("/who")
		r := regexp.MustCompile(`class="who">(.*?)</p>`)
		a, c := grabRe(t, r, w1), grabRe(t, r, w2)
		if a == "" || c == "" || a == c || grabRe(t, r, w1again) != a {
			t.Fatalf("who: %q %q %q", a, c, grabRe(t, r, w1again))
		}
	})

	t.Run("a host mount gets the rows", func(t *testing.T) {
		_, html := b.get("/hosted")
		if !strings.Contains(html, `class="n">3</p>`) || e.h.count("mount Hosted") != 1 {
			t.Fatalf("%s %v", html, e.h.counts)
		}
	})
}

func TestReadsRefused(t *testing.T) {
	dir, db := newShop(t)

	// no database declared: the manifest is refused
	m := readsManifest(dir)
	delete(m, "db")
	if e := startReads(t, m, db); e.ready == nil || !strings.Contains(e.ready.Error(), `the manifest declares no database ("db")`) {
		t.Fatalf("no db: %v", e.ready)
	}

	// a wrong column fails ready with the driver's message and the place
	m = readsManifest(dir)
	var comps []any
	b, _ := json.Marshal(m["components"])
	json.Unmarshal(bytes.Replace(b, []byte("select id, total, status, paid from orders"), []byte("select id, totl from orders"), 1), &comps)
	m["components"] = comps
	e := startReads(t, m, db)
	var he *host.Error
	if !errors.As(e.ready, &he) || !strings.Contains(he.Message, "the read Order.load (pages/order.vuka.html:4)") || !strings.Contains(he.Message, "totl") {
		t.Fatalf("a wrong column: %v", e.ready)
	}
}

// An in-memory SQLite database is the host's process's alone: ready fails.
func TestReadsRefuseMemory(t *testing.T) {
	dir, db := newShop(t)
	t.Setenv("DB_URL", "sqlite://:memory:")
	if e := startReads(t, readsManifest(dir), db); e.ready == nil || !strings.Contains(e.ready.Error(), "in-memory SQLite database") {
		t.Fatalf("ready: %v", e.ready)
	}
}

// DB_URL wins over vuka.toml, as for every setting: the engine reads the
// database its environment names, an absolute path here.
func TestReadsDBURLFromEnv(t *testing.T) {
	dir, db := newShop(t)
	if err := os.Rename(filepath.Join(dir, "shop.db"), filepath.Join(dir, "moved.db")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DB_URL", "sqlite:///"+filepath.Join(dir, "moved.db"))
	e := startReads(t, readsManifest(dir), db)
	if e.ready != nil {
		t.Fatalf("ready: %v", e.ready)
	}
	if _, html := e.browser(t).get("/orders"); grabRe(t, ordersRe, html) != "<li>1|10.5|open</li><li>2|20|open</li>" {
		t.Fatalf("%s", html)
	}
}

// The same pages against PostgreSQL and MySQL, each in a throwaway schema
// (database) of the server VUKA_TEST_POSTGRES_URL / VUKA_TEST_MYSQL_URL
// names: skipped without.
func TestReadsServers(t *testing.T) {
	for _, tc := range []struct{ env, driver string }{{"VUKA_TEST_POSTGRES_URL", "pgx"}, {"VUKA_TEST_MYSQL_URL", "mysql"}} {
		t.Run(tc.driver, func(t *testing.T) {
			raw := os.Getenv(tc.env)
			if raw == "" {
				t.Skipf("no %s", tc.env)
			}
			schema := fmt.Sprintf("vkreads%d", time.Now().UnixNano()%1e9)
			admin, url := serverDB(t, tc.driver, raw, schema)
			for _, q := range []string{
				`create table orders (id integer primary key, total float not null, status varchar(20) not null, paid boolean not null)`,
				`insert into orders (id, total, status, paid) values (1, 10.5, 'open', false), (2, 20, 'open', true), (3, 30, 'shipped', true)`,
			} {
				if _, err := admin.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			dir, db := newShop(t)
			os.WriteFile(filepath.Join(dir, "vuka.toml"), []byte(fmt.Sprintf("[db]\nurl = %q\n", url)), 0o644)
			e := startReads(t, readsManifest(dir), db)
			if e.ready != nil {
				t.Fatalf("ready: %v", e.ready)
			}
			b := e.browser(t)
			if _, html := b.get("/orders"); grabRe(t, ordersRe, html) != "<li>1|10.5|open</li><li>2|20|open</li>" {
				t.Fatalf("%s", html)
			}
			if _, html := b.get("/orders/2"); grabRe(t, orderRe, html) != "2|20|open|true" {
				t.Fatalf("%s", html)
			}
			if code, _ := b.get("/orders/9"); code != http.StatusNotFound {
				t.Fatalf("%d", code)
			}
			if n := e.h.calls(); n != 0 {
				t.Fatalf("%d host calls", n)
			}
		})
	}
}

// serverDB makes a throwaway schema on the server raw names and returns a
// connection to it and the URL reads open it by.
func serverDB(t *testing.T, driver, raw, schema string) (*sql.DB, string) {
	t.Helper()
	u, err := neturl.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if driver == "pgx" {
		root, err := sql.Open("pgx", raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { root.Exec("drop schema " + schema + " cascade"); root.Close() })
		if _, err := root.Exec("create schema " + schema); err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		db, err := sql.Open("pgx", u.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db, u.String()
	}
	pw, _ := u.User.Password()
	dsn := fmt.Sprintf("%s:%s@tcp(%s)/", u.User.Username(), pw, u.Host)
	root, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Exec("drop database " + schema); root.Close() })
	if _, err := root.Exec("create database " + schema); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("mysql", dsn+schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	u.Path = "/" + schema
	return db, u.String()
}
