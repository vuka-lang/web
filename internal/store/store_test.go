package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/glebarez/go-sqlite"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
)

// backend makes two stores on one backend — two engines' — for a test.
type backend struct {
	name string
	open func(t *testing.T) (a, b Store)
}

// backends are every backend this machine reaches: memory, redis (the fake
// server), sqlite (a file), and PostgreSQL and MySQL when
// VUKA_TEST_POSTGRES_URL / VUKA_TEST_MYSQL_URL name a database.
func backends(t *testing.T) []backend {
	bs := []backend{
		{"memory", func(t *testing.T) (Store, Store) { s := NewMemory(nil); return s, s }},
		{"redis", func(t *testing.T) (Store, Store) {
			srv, err := redisfake.Start("pw")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(srv.Close)
			return dialTest(t, srv.URL()), dialTest(t, srv.URL())
		}},
		{"sqlite", func(t *testing.T) (Store, Store) {
			file := filepath.Join(t.TempDir(), "app.db")
			return sqlTest(t, "sqlite", file+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(wal)"), sqlTest(t, "sqlite", file+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(wal)")
		}},
	}
	for _, db := range []struct{ env, dialect, driver string }{{"VUKA_TEST_POSTGRES_URL", "postgres", "pgx"}, {"VUKA_TEST_MYSQL_URL", "mysql", "mysql"}} {
		dsn := os.Getenv(db.env)
		if dsn == "" {
			continue
		}
		bs = append(bs, backend{db.dialect, func(t *testing.T) (Store, Store) {
			prefix := fmt.Sprintf("t%d:", time.Now().UnixNano())
			return sqlOn(t, db.driver, db.dialect, dsn, prefix), sqlOn(t, db.driver, db.dialect, dsn, prefix)
		}})
	}
	return bs
}

func dialTest(t *testing.T, url string) Store {
	s, err := DialRedis(context.Background(), url, "test:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func sqlTest(t *testing.T, dialect, dsn string) Store {
	return sqlOn(t, dialect, dialect, dsn, "")
}

func sqlOn(t *testing.T, driver, dialect, dsn, prefix string) Store {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if dialect == "sqlite" {
		db.SetMaxOpenConns(1)
	}
	s, err := OpenSQL(context.Background(), db, dialect, prefix, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func each(t *testing.T, f func(t *testing.T, a, b Store)) {
	for _, bk := range backends(t) {
		t.Run(bk.name, func(t *testing.T) {
			a, b := bk.open(t)
			f(t, a, b)
		})
	}
}

var ctx = context.Background()

func is(t *testing.T) func(bool, error) bool {
	return func(v bool, err error) bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestValues(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		if _, ok := must2(t)(a.Get(ctx, "k")); ok {
			t.Fatal("a key never set")
		}
		if err := a.Set(ctx, "k", []byte("v1"), 0); err != nil {
			t.Fatal(err)
		}
		if v, ok := must2(t)(b.Get(ctx, "k")); !ok || string(v) != "v1" {
			t.Fatalf("the other engine reads %q %v", v, ok)
		}
		if err := a.Set(ctx, "empty", []byte{}, 0); err != nil {
			t.Fatal(err)
		}
		if v, ok := must2(t)(b.Get(ctx, "empty")); !ok || v == nil || len(v) != 0 {
			t.Fatalf("an empty value reads %v %v", v, ok)
		}
		bin := []byte{0, 1, 2, 255, '\r', '\n'}
		a.Set(ctx, "bin", bin, 0)
		if v, _ := must2(t)(b.Get(ctx, "bin")); string(v) != string(bin) {
			t.Fatalf("bytes: %v", v)
		}
		if err := b.Delete(ctx, "k"); err != nil {
			t.Fatal(err)
		}
		if _, ok := must2(t)(a.Get(ctx, "k")); ok {
			t.Fatal("deleted")
		}
		if err := a.Delete(ctx, "never"); err != nil {
			t.Fatal(err)
		}
		if a.Set(ctx, "", nil, 0) == nil || a.Set(ctx, strings.Repeat("x", MaxKey+1), nil, 0) == nil {
			t.Fatal("bad keys taken")
		}
		if k := Key("p:", strings.Repeat("x", 400)); len(k) > MaxKey || !strings.HasPrefix(k, "p:#") {
			t.Fatalf("Key: %q", k)
		}
	})
}

func must2(t *testing.T) func([]byte, bool, error) ([]byte, bool) {
	return func(v []byte, ok bool, err error) ([]byte, bool) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v, ok
	}
}

// A value ends once its ttl passes, for every engine; a swap or a lease
// sees an ended value as none.
func TestTTL(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		a.Set(ctx, "t", []byte("x"), 150*time.Millisecond)
		a.Set(ctx, "forever", []byte("y"), 0)
		if _, ok := must2(t)(b.Get(ctx, "t")); !ok {
			t.Fatal("before its ttl")
		}
		time.Sleep(300 * time.Millisecond)
		if _, ok := must2(t)(b.Get(ctx, "t")); ok {
			t.Fatal("after its ttl")
		}
		if _, ok := must2(t)(b.Get(ctx, "forever")); !ok {
			t.Fatal("no ttl ended")
		}
		if !is(t)(b.CompareAndSwap(ctx, "t", nil, []byte("new"), 0)) {
			t.Fatal("an ended value blocks a swap from nothing")
		}
		a.Set(ctx, "l", []byte("h1"), 100*time.Millisecond)
		time.Sleep(250 * time.Millisecond)
		if !is(t)(b.Acquire(ctx, "l", "h2", time.Second)) {
			t.Fatal("an ended lease blocks another holder")
		}
	})
}

func TestCompareAndSwap(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		if !is(t)(a.CompareAndSwap(ctx, "c", nil, []byte("1"), 0)) {
			t.Fatal("from nothing")
		}
		if is(t)(b.CompareAndSwap(ctx, "c", nil, []byte("2"), 0)) {
			t.Fatal("from nothing, when there is a value")
		}
		if is(t)(b.CompareAndSwap(ctx, "c", []byte("0"), []byte("2"), 0)) {
			t.Fatal("from a value it doesn't hold")
		}
		if !is(t)(b.CompareAndSwap(ctx, "c", []byte("1"), []byte("2"), 0)) {
			t.Fatal("from its value")
		}
		if !is(t)(b.CompareAndSwap(ctx, "c", []byte("2"), []byte("2"), time.Hour)) {
			t.Fatal("to the same value")
		}
		if is(t)(a.CompareAndSwap(ctx, "none", []byte("x"), []byte("y"), 0)) {
			t.Fatal("from a value, when there is none")
		}
		if v, _ := must2(t)(a.Get(ctx, "c")); string(v) != "2" {
			t.Fatalf("%q", v)
		}
	})
}

// Writers on two engines racing on one key lose no update: Update's swaps
// retry until they land.
func TestUpdateRace(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		const writers, each = 6, 25
		var wg sync.WaitGroup
		for w := range writers {
			s := a
			if w%2 == 1 {
				s = b
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range each {
					_, err := Update(ctx, s, "n", func(old []byte) ([]byte, time.Duration, error) {
						n, _ := strconv.Atoi(string(old))
						return []byte(strconv.Itoa(n + 1)), time.Hour, nil
					})
					if err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if v, _ := must2(t)(a.Get(ctx, "n")); string(v) != strconv.Itoa(writers*each) {
			t.Fatalf("lost updates: %s, want %d", v, writers*each)
		}
	})
}

func TestLeases(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		if !is(t)(a.Acquire(ctx, "lock", "a", time.Second)) {
			t.Fatal("acquire")
		}
		if is(t)(b.Acquire(ctx, "lock", "b", time.Second)) {
			t.Fatal("another holder acquired a held lease")
		}
		if !is(t)(a.Acquire(ctx, "lock", "a", time.Second)) {
			t.Fatal("the holder's acquire renews")
		}
		if is(t)(b.Renew(ctx, "lock", "b", time.Second)) || is(t)(b.Release(ctx, "lock", "b")) {
			t.Fatal("another holder renewed or released")
		}
		if !is(t)(a.Renew(ctx, "lock", "a", time.Second)) {
			t.Fatal("renew")
		}
		if v, _ := must2(t)(b.Get(ctx, "lock")); string(v) != "a" {
			t.Fatalf("a lease's value is its holder: %q", v)
		}
		if !is(t)(a.Release(ctx, "lock", "a")) {
			t.Fatal("release")
		}
		if is(t)(a.Release(ctx, "lock", "a")) || is(t)(a.Renew(ctx, "lock", "a", time.Second)) {
			t.Fatal("a released lease released or renewed")
		}
		if !is(t)(b.Acquire(ctx, "lock", "b", time.Second)) {
			t.Fatal("acquire after release")
		}
		if _, err := a.Acquire(ctx, "x", "a", 0); err == nil {
			t.Fatal("a lease without a ttl")
		}
	})
}

// Of holders racing for one lease on two engines, one gets it.
func TestLeaseRace(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		for round := range 5 {
			key := "tick:" + strconv.Itoa(round)
			var won atomic.Int32
			var wg sync.WaitGroup
			for h := range 8 {
				s := a
				if h%2 == 1 {
					s = b
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					ok, err := s.Acquire(ctx, key, "holder-"+strconv.Itoa(h), time.Minute)
					if err != nil {
						t.Error(err)
					}
					if ok {
						won.Add(1)
					}
				}()
			}
			wg.Wait()
			if n := won.Load(); n != 1 {
				t.Fatalf("round %d: %d holders got the lease", round, n)
			}
		}
	})
}

// The memory store tells a watcher of a key's set, delete, release and
// expiry.
func TestWatch(t *testing.T) {
	s := NewMemory(nil)
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("no news of %s", what)
		}
	}
	ch, _ := s.Watch("k")
	s.Set(ctx, "k", []byte("1"), 0)
	wait(ch, "a set")
	ch, _ = s.Watch("k")
	s.Delete(ctx, "k")
	wait(ch, "a delete")
	s.Acquire(ctx, "l", "h", time.Minute)
	ch, _ = s.Watch("l")
	s.Release(ctx, "l", "h")
	wait(ch, "a release")
	s.Acquire(ctx, "l", "h", 100*time.Millisecond)
	ch, _ = s.Watch("l")
	wait(ch, "an expiry")
	ch, stop := s.Watch("q")
	stop()
	s.Set(ctx, "q", nil, 0)
	select {
	case <-ch:
		t.Fatal("a stopped watch told")
	default:
	}
}

func TestIncr(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		for want := int64(1); want <= 3; want++ {
			s := a
			if want%2 == 0 {
				s = b // engines of one app count together
			}
			n, err := s.Incr(ctx, "hits", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if n != want {
				t.Fatalf("count %d, want %d", n, want)
			}
		}
		// a counter whose ttl passed counts from 1 again
		if _, err := a.Incr(ctx, "gone", 150*time.Millisecond); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if n, err := b.Incr(ctx, "gone", time.Hour); err != nil || n != 1 {
			t.Fatalf("after its ttl: %d %v, want 1", n, err)
		}
		// later increments leave a counter's ttl as it is
		if n, err := b.Incr(ctx, "gone", time.Hour); err != nil || n != 2 {
			t.Fatalf("within its ttl: %d %v, want 2", n, err)
		}
	})
}

func TestIncrRace(t *testing.T) {
	each(t, func(t *testing.T, a, b Store) {
		const writers, each = 6, 25
		var wg sync.WaitGroup
		var max atomic.Int64
		for w := range writers {
			s := a
			if w%2 == 1 {
				s = b
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range each {
					n, err := s.Incr(ctx, "n", time.Hour)
					if err != nil {
						t.Error(err)
						return
					}
					for {
						cur := max.Load()
						if n <= cur || max.CompareAndSwap(cur, n) {
							break
						}
					}
				}
			}()
		}
		wg.Wait()
		if max.Load() != writers*each {
			t.Fatalf("lost increments: %d, want %d", max.Load(), writers*each)
		}
	})
}
