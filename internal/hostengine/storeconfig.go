package hostengine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// The engine's store (#226, internal/store): where it keeps the visitors'
// sessions and sign-ins, the users' versions and revocations, the opaque
// tokens, the login throttle's counts and the crons' tick claims — the
// app's [server] store:
//
//   - "memory" (the default): the engine's memory. A restart signs every
//     visitor out and ends every token; replicas each keep their own, so
//     a visitor stays on one engine.
//   - "redis": the [server] relay's Redis, under the app's keys
//     (vuka:<app>:…). Survives restarts; every engine on it shares it.
//   - "db": the table vuka_store of the app's [db] database, which the
//     engine opens as for its reads. Survives restarts; every engine on
//     the database shares it.
//
// The page cache and the shared cache's values stay each engine's memory
// (pagecache.go, kvcache.go): a cache is rebuilt from the app's data, and
// a network round trip per get would undo it.

// dialectOf is a host program's name for its database's dialect as the
// store knows it: Laravel's "pgsql" and "mariadb" included.
func dialectOf(name string) string {
	if d, ok := dbSchemes[strings.ToLower(name)]; ok {
		return d
	}
	if strings.EqualFold(name, "pgsql") {
		return "postgres"
	}
	return name
}

// storeSetting is the app's [server] store, checked against what it
// needs.
func storeSetting(cfg Config, hosted bool, rs replicaSettings, appCfg map[string]any) (string, error) {
	kind := cfg.Store
	if kind == "" && hosted {
		var err error
		if kind, err = configString("server.store"); err != nil {
			return "", err
		}
	}
	switch kind {
	case "", store.Memory:
		return store.Memory, nil
	case store.Redis:
		if rs.relay == "" {
			return "", fmt.Errorf("server.store is %q, and no server.relay is set: the store lives on the relay's Redis — set server.relay (SERVER_RELAY) to its redis:// URL", kind)
		}
		return kind, nil
	case store.DB:
		if cfg.DB != nil {
			return kind, nil
		}
		if url, _ := dbSection(appCfg)["url"].(string); url == "" {
			return "", fmt.Errorf("server.store is %q, and the app's [db] sets no url: the store is a table of the app's database — declare [db] and set its url (DB_URL)", kind)
		}
		return kind, nil
	}
	return "", fmt.Errorf("server.store is %q: memory (the default), redis (the relay's Redis) or db (the app's [db] database)", kind)
}

func dbSection(appCfg map[string]any) map[string]any {
	sec, _ := appCfg[host.DBSection].(map[string]any)
	return sec
}

// openStore opens the store kind names: redis on the relay's URL, db on
// the app's database — the reads' pool when the engine has one and it
// writes (PostgreSQL, MySQL), else a pool of its own.
func openStore(ctx context.Context, cfg Config, kind string, m *host.Manifest, rs replicaSettings, appCfg map[string]any, rd *reads) (store.Store, error) {
	prefix := "vuka:" + m.Name + ":"
	switch kind {
	case store.Redis:
		st, err := store.DialRedis(ctx, rs.relay, prefix)
		if err != nil {
			return nil, fmt.Errorf("server.store: %w", err)
		}
		return st, nil
	case store.DB:
		if cfg.DB != nil {
			st, err := store.OpenSQL(ctx, cfg.DB, dialectOf(cfg.DBDialect), prefix, false)
			if err != nil {
				return nil, fmt.Errorf("server.store: %w", err)
			}
			return st, nil
		}
		sec := dbSection(appCfg)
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
			return nil, fmt.Errorf("server.store: %w", err)
		}
		busy := 5 * time.Second
		if s, ok := number(sec["busy_timeout"]); ok && s > 0 {
			busy = time.Duration(s * float64(time.Second))
		}
		db, own := (*sql.DB)(nil), true
		switch {
		case rd != nil && u.dialect != "sqlite":
			db, own = rd.db, false // the reads' pool: a SQLite one is query-only
		case u.dialect == "sqlite":
			// one writer: SQLite serialises writes anyway, and a busy
			// timeout waits out another engine's
			if db, err = openDB("sqlite", u.path+fmt.Sprintf("?_pragma=busy_timeout(%d)", busy.Milliseconds())); err == nil {
				db.SetMaxOpenConns(1)
			}
		default:
			driver, dsn := u.driver(busy)
			if db, err = openDB(driver, dsn); err == nil {
				db.SetMaxOpenConns(4)
				db.SetConnMaxIdleTime(5 * time.Minute)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("server.store: [db] url %s: %v", u.redacted, err)
		}
		st, err := store.OpenSQL(ctx, db, u.dialect, prefix, own)
		if err != nil {
			if own {
				db.Close()
			}
			return nil, fmt.Errorf("server.store: [db] url %s: %v", u.redacted, err)
		}
		return st, nil
	}
	if testDefaultStore != nil {
		return testDefaultStore(prefix), nil
	}
	return store.NewMemory(nil), nil
}

// testDefaultStore, set by tests (VUKA_TEST_STORE), stands for the memory
// store: the package's suites run on every backend.
var testDefaultStore func(prefix string) store.Store

// storeCronLock is the app's web.CronLock on a shared store: a tick is a
// lease taken once — every engine schedules the same ticks, the one whose
// claim lands runs it.
type storeCronLock struct {
	st     store.Store
	prefix string
}

func (l storeCronLock) Claim(ctx context.Context, name string, tick time.Time) (bool, error) {
	return l.st.Acquire(ctx, store.Key(l.prefix+"cron:", name+":"+tick.UTC().Format(time.RFC3339Nano)), randomID(), time.Hour)
}

// storeOptions are the app's options for its store: on a shared store
// without a relay, the crons' lock. With a relay the replicas' lock claims
// a tick (replicas.go) — a lease of this seam's on the relay's Redis too.
func storeOptions(st store.Store, rep *replicas) []web.Option {
	if !st.Shared() || rep != nil {
		return nil
	}
	return []web.Option{web.Provide(func() web.CronLock { return storeCronLock{st: st} })}
}

func (e *engine) openStore(ctx context.Context, m *host.Manifest, caps hostproto.Caps, rs replicaSettings) (store.Store, error) {
	kind, err := storeSetting(e.cfg, hosted(m, caps), rs, e.config)
	if err != nil {
		return nil, err
	}
	return openStore(ctx, e.cfg, kind, m, rs, e.config, e.reads)
}

func (e *engine) closeStore() {
	if e.store != nil {
		e.store.Close()
	}
}
