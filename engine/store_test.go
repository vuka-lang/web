package engine_test

import (
	"context"
	"database/sql"
	"io"
	"log"
	"os/exec"
	"strings"
	"testing"
	"time"

	_ "github.com/glebarez/go-sqlite"
	"github.com/vuka-lang/web/v2/engine"
)

func newOn(t *testing.T, cfg engine.Config) (*engine.Engine, error) {
	t.Helper()
	cfg.Manifest, cfg.Host = manifest(t), echoHost{}
	cfg.Log = log.New(io.Discard, "", 0)
	cfg.ShutdownTimeout = 2 * time.Second
	return engine.New(context.Background(), cfg)
}

// The db store takes the program's own handle: its table is made there, and
// the engine closes nothing it was handed.
func TestStoreOnTheHostsDB(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, dialect := range []string{"sqlite"} {
		e, err := newOn(t, engine.Config{Store: "db", DB: db, DBDialect: dialect})
		if err != nil {
			t.Fatalf("%s: %v", dialect, err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM vuka_store`).Scan(&n); err != nil {
			t.Fatalf("%s: the store's table: %v", dialect, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := e.Close(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := db.Ping(); err != nil {
			t.Fatalf("%s: the engine closed the program's handle: %v", dialect, err)
		}
	}
}

func TestStoreDBNeedsADatabase(t *testing.T) {
	if _, err := newOn(t, engine.Config{Store: "db"}); err == nil || !strings.Contains(err.Error(), "[db]") {
		t.Fatalf("a db store without a database: %v", err)
	}
	db, _ := sql.Open("sqlite", ":memory:")
	defer db.Close()
	if _, err := newOn(t, engine.Config{Store: "db", DB: db, DBDialect: "oracle"}); err == nil || !strings.Contains(err.Error(), "oracle") {
		t.Fatalf("an unknown dialect: %v", err)
	}
}

// The library links no SQLite driver, so a program can link its own under
// the same name.
func TestLinksNoSQLiteDriver(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/vuka-lang/web/v2/engine").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	for _, bad := range []string{"github.com/glebarez/go-sqlite", "modernc.org/sqlite"} {
		if strings.Contains(string(out), bad+"\n") {
			t.Fatalf("the engine links %s", bad)
		}
	}
}
