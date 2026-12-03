package hostengine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
	"github.com/vuka-lang/web/v2/internal/store"
)

// The store seam (#226) in the engine. VUKA_TEST_STORE=redis|sqlite|postgres
// runs the package's suites — sessions, identity, tokens, crons, caches —
// with that backend where they would use memory: each engine a prefix of
// its own on one fake Redis, one SQLite file or the database
// VUKA_TEST_POSTGRES_URL names.
func TestMain(m *testing.M) {
	cleanup, err := useTestStore(os.Getenv("VUKA_TEST_STORE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "VUKA_TEST_STORE:", err)
		os.Exit(2)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func useTestStore(kind string) (func(), error) {
	// each engine a prefix of its own, unique to this run: a database
	// outlives the run, and a tick claimed or a login throttled in an
	// earlier one mustn't reach this one
	var n atomic.Int64
	run := strconv.FormatInt(time.Now().UnixNano(), 36)
	prefix := func(p string) string { return fmt.Sprintf("%st%s-%d:", p, run, n.Add(1)) }
	switch kind {
	case "", "memory":
		return func() {}, nil
	case "redis":
		srv, err := redisfake.Start("")
		if err != nil {
			return nil, err
		}
		testDefaultStore = func(p string) store.Store {
			st, err := store.DialRedis(context.Background(), srv.URL(), prefix(p))
			if err != nil {
				panic(err)
			}
			return st
		}
		return srv.Close, nil
	case "sqlite", "postgres":
		driver, dsn := "sqlite", ""
		var dir string
		if kind == "sqlite" {
			var err error
			if dir, err = os.MkdirTemp("", "vkst"); err != nil {
				return nil, err
			}
			dsn = filepath.Join(dir, "store.db") + "?_pragma=busy_timeout(10000)"
		} else if dsn = os.Getenv("VUKA_TEST_POSTGRES_URL"); dsn == "" {
			return nil, fmt.Errorf("postgres needs VUKA_TEST_POSTGRES_URL")
		} else {
			driver = "pgx"
		}
		db, err := sql.Open(driver, dsn)
		if err != nil {
			return nil, err
		}
		if kind == "sqlite" {
			db.SetMaxOpenConns(1)
		}
		testDefaultStore = func(p string) store.Store {
			st, err := store.OpenSQL(context.Background(), db, kind, prefix(p), false)
			if err != nil {
				panic(err)
			}
			return st
		}
		return func() {
			db.Exec("DELETE FROM " + store.Table + " WHERE k LIKE '%:t" + run + "-%'")
			db.Close()
			os.RemoveAll(dir)
		}, nil
	}
	return nil, fmt.Errorf("%q isn't memory, redis, sqlite or postgres", kind)
}

// Two engines on one Redis store: a page joined on one, of a visitor
// signed in on the other, is refused at its next event once the user is
// revoked on the first — and once signed out there; a refresh there
// reaches it too. Each engine's own pages close at once (CloseLive).
func TestStoreSharedLivePages(t *testing.T) {
	srv, err := redisfake.Start("")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	cfg := Config{Store: store.Redis, Relay: srv.URL(), LiveKey: "0123456789abcdef0123456789abcdef"}
	baseA, hA, pcA := startIdentityWith(t, cfg, defaultIdentity)
	baseB, hB, _ := startIdentityWith(t, cfg, defaultIdentity)

	a := newBrowser(t, baseA)
	b := &browser{t: t, base: baseB, c: a.c} // the same browser, routed to b
	if res, _ := a.do("POST", "/signin?u=7"); res.StatusCode != 303 {
		t.Fatalf("sign-in on a: %d", res.StatusCode)
	}
	if v := b.me(); v.User == nil || v.User.ID != "7" || v.Values["seen"] != true {
		t.Fatalf("b's visitor: %+v", v)
	}
	// refresh_user on a: b's page's next event carries the new user
	ws, html := b.join("/mine")
	hA.setUser("7", &testUser{name: "Annie", perms: []string{"orders.*"}})
	hB.setUser("7", &testUser{name: "Annie", perms: []string{"orders.*"}})
	if err := pcA.Call(context.Background(), "refresh_user", host.RefreshUserRequest{ID: "7"}, nil); err != nil {
		t.Fatal(err)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, html) + ":Inc", "event": "click"})
	must(t, ws)
	if ev := hB.last(t, "event"); ev.User == nil || ev.User.Record.(map[string]any)["name"] != "Annie" {
		t.Fatalf("b's event after a's refresh_user: %+v", ev.User)
	}

	// revoke_user on a: b's page's next event is refused, b's gate too
	if err := pcA.Call(context.Background(), "revoke_user", host.RevokeUserRequest{ID: "7"}, nil); err != nil {
		t.Fatal(err)
	}
	send(t, ws, map[string]any{"type": "event", "ref": 3, "target": instanceID(t, html) + ":Inc", "event": "click"})
	if m := must(t, ws); m.Error == "" {
		t.Fatalf("an event on b after a's revoke: %+v", m)
	}
	if res, _ := b.do("GET", "/secret"); res.StatusCode != 401 {
		t.Fatalf("b's gate after a's revoke: %d", res.StatusCode)
	}

	// a sign-out on b: a's joined page closes at its next event's gate
	a.do("POST", "/signin?u=8")
	wsA, htmlA := a.join("/mine")
	if res, _ := b.do("POST", "/signout"); res.StatusCode != 303 {
		t.Fatalf("sign-out on b: %d", res.StatusCode)
	}
	send(t, wsA, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, htmlA) + ":Inc", "event": "click"})
	if m := must(t, wsA); m.Error == "" {
		t.Fatalf("an event on a after b's sign-out: %+v", m)
	}
	if v := a.me(); v.User != nil {
		t.Fatalf("a after b's sign-out: %+v", v.User)
	}
}

// Session writes racing on two engines over one Redis lose nothing: each
// is a swap retried until it lands.
func TestStoreSessionWritesRace(t *testing.T) {
	srv, err := redisfake.Start("")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	var engines [2]*visits
	for i := range engines {
		st, err := store.DialRedis(ctx, srv.URL(), "vuka:race:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		engines[i] = newVisitsOn(st)
	}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				if err := engines[w%2].apply(ctx, "k", map[string]any{fmt.Sprintf("w%d-%d", w, i): true}, nil, time.Hour); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	vals, err := engines[0].values(ctx, "k")
	if err != nil || len(vals) != 80 {
		t.Fatalf("%d values of 80 (%v)", len(vals), err)
	}
}
