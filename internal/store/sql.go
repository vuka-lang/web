package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// SQLStore is the db backend: one table of the app's database,
//
//	vuka_store (k  VARCHAR(255) PRIMARY KEY,  -- the key, prefixed (VARBINARY on MySQL)
//	            v  BLOB / BYTEA / LONGBLOB,   -- the value
//	            x  BIGINT,                    -- when it ends, Unix ms; 0 never
//	            n  BIGINT)                    -- a write counter
//
// made at open when missing. Every write is one statement: a swap is an
// UPDATE … WHERE v = old (or an INSERT that does nothing on a conflict),
// its affected row count the answer — the write counter makes every
// swap's UPDATE change its row, as MySQL counts only changed rows. Ended
// rows read as absent and are swept now and then.
type SQLStore struct {
	db      *sql.DB
	dialect string // sqlite, postgres, mysql
	prefix  string
	own     bool // Close closes db
	now     func() time.Time

	q sqlQueries

	mu     sync.Mutex
	writes int
	swept  time.Time
}

// Table is the db store's table.
const Table = "vuka_store"

type sqlQueries struct {
	get, set, del, insert, update, release, expired, sweep, incr string
}

// OpenSQL is a store on db, whose dialect is sqlite, postgres or mysql:
// the table made when missing. own makes Close close db.
func OpenSQL(ctx context.Context, db *sql.DB, dialect, prefix string, own bool) (*SQLStore, error) {
	s := &SQLStore{db: db, dialect: dialect, prefix: prefix, own: own, now: time.Now}
	key, blob := "VARCHAR(255)", ""
	switch dialect {
	case "sqlite":
		blob = "BLOB"
	case "postgres":
		blob = "BYTEA"
	case "mysql":
		key, blob = "VARBINARY(255)", "LONGBLOB" // keys compare as bytes, not by a collation
	default:
		return nil, fmt.Errorf("store: the dialect %q isn't sqlite, postgres or mysql", dialect)
	}
	ddl := "CREATE TABLE IF NOT EXISTS " + Table + " (k " + key + " NOT NULL PRIMARY KEY, v " + blob + " NOT NULL, x BIGINT NOT NULL, n BIGINT NOT NULL)"
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return nil, fmt.Errorf("store: making the table %s: %w", Table, err)
	}
	s.q = s.queries()
	return s, nil
}

// queries are the dialect's statements, placeholders bound positionally.
func (s *SQLStore) queries() sqlQueries {
	ph := func(sql string) string {
		if s.dialect != "postgres" {
			return sql
		}
		var b strings.Builder
		n := 0
		for _, r := range sql {
			if r == '?' {
				n++
				fmt.Fprintf(&b, "$%d", n)
				continue
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	t := Table
	q := sqlQueries{
		get:     "SELECT v, x FROM " + t + " WHERE k = ?",
		del:     "DELETE FROM " + t + " WHERE k = ?",
		update:  "UPDATE " + t + " SET v = ?, x = ?, n = n + 1 WHERE k = ? AND v = ? AND (x = 0 OR x > ?)",
		release: "DELETE FROM " + t + " WHERE k = ? AND v = ? AND (x = 0 OR x > ?)",
		expired: "DELETE FROM " + t + " WHERE k = ? AND x <> 0 AND x <= ?",
		sweep:   "DELETE FROM " + t + " WHERE x <> 0 AND x <= ?",
	}
	if s.dialect == "mysql" {
		q.set = "INSERT INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1) ON DUPLICATE KEY UPDATE v = VALUES(v), x = VALUES(x), n = n + 1"
		q.insert = "INSERT IGNORE INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1)"
		// the count comes back without a second query: 1 row affected is a
		// fresh counter (1); 2 is an update, LAST_INSERT_ID carrying n
		q.incr = "INSERT INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1) ON DUPLICATE KEY UPDATE n = LAST_INSERT_ID(n + 1)"
	} else {
		q.set = "INSERT INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1) ON CONFLICT (k) DO UPDATE SET v = excluded.v, x = excluded.x, n = " + t + ".n + 1"
		q.insert = "INSERT INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1) ON CONFLICT (k) DO NOTHING"
		q.incr = "INSERT INTO " + t + " (k, v, x, n) VALUES (?, ?, ?, 1) ON CONFLICT (k) DO UPDATE SET n = " + t + ".n + 1 RETURNING n"
	}
	q.get, q.set, q.del, q.insert, q.update, q.release, q.expired, q.sweep, q.incr =
		ph(q.get), ph(q.set), ph(q.del), ph(q.insert), ph(q.update), ph(q.release), ph(q.expired), ph(q.sweep), ph(q.incr)
	return q
}

func (s *SQLStore) Shared() bool { return true }

func (s *SQLStore) Close() error {
	if s.own {
		return s.db.Close()
	}
	return nil
}

func (s *SQLStore) ms() int64 { return s.now().UnixMilli() }

// until is a ttl's end, Unix ms; 0 for none.
func (s *SQLStore) until(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	return s.ms() + max(ttl.Milliseconds(), 1)
}

func (s *SQLStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := checkKey(key); err != nil {
		return nil, false, err
	}
	var v []byte
	var x int64
	err := s.db.QueryRowContext(ctx, s.q.get, s.prefix+key).Scan(&v, &x)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if x != 0 && x <= s.ms() {
		return nil, false, nil
	}
	if v == nil {
		v = []byte{}
	}
	return v, true, nil
}

func (s *SQLStore) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := checkKey(key); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.q.set, s.prefix+key, nonNil(val), s.until(ttl))
	s.wrote(ctx)
	return err
}

func (s *SQLStore) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, s.q.del, s.prefix+key)
	return err
}

// Incr is one upsert adding one (RETURNING the count; on MySQL
// LAST_INSERT_ID carries it) — after dropping the key's ended row, so an
// ended counter counts from 1 again.
func (s *SQLStore) Incr(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	if err := checkKey(key); err != nil {
		return 0, err
	}
	k := s.prefix + key
	if _, err := s.db.ExecContext(ctx, s.q.expired, k, s.ms()); err != nil {
		return 0, err
	}
	defer s.wrote(ctx)
	if s.dialect == "mysql" {
		res, err := s.db.ExecContext(ctx, s.q.incr, k, []byte{}, s.until(ttl))
		if err != nil {
			return 0, err
		}
		if rows, err := res.RowsAffected(); err != nil {
			return 0, err
		} else if rows == 1 { // inserted: a fresh counter
			return 1, nil
		}
		return res.LastInsertId()
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, s.q.incr, k, []byte{}, s.until(ttl)).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *SQLStore) CompareAndSwap(ctx context.Context, key string, old, val []byte, ttl time.Duration) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	k := s.prefix + key
	var res sql.Result
	var err error
	if old == nil {
		// an ended row is no value: drop it, then insert unless another
		// writer's row is there
		if _, err = s.db.ExecContext(ctx, s.q.expired, k, s.ms()); err != nil {
			return false, err
		}
		res, err = s.db.ExecContext(ctx, s.q.insert, k, nonNil(val), s.until(ttl))
	} else {
		res, err = s.db.ExecContext(ctx, s.q.update, nonNil(val), s.until(ttl), k, old, s.ms())
	}
	if err != nil {
		return false, err
	}
	s.wrote(ctx)
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLStore) Acquire(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	ok, err := s.CompareAndSwap(ctx, key, nil, []byte(holder), ttl)
	if ok || err != nil {
		return ok, err
	}
	return s.Renew(ctx, key, holder, ttl)
}

func (s *SQLStore) Renew(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	return s.CompareAndSwap(ctx, key, []byte(holder), []byte(holder), ttl)
}

func (s *SQLStore) Release(ctx context.Context, key, holder string) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, s.q.release, s.prefix+key, []byte(holder), s.ms())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// sweepEvery is how often the ended rows are deleted, at most: on a
// write, once this long passed since the last sweep.
const sweepEvery = 10 * time.Minute

// wrote sweeps the ended rows now and then.
func (s *SQLStore) wrote(ctx context.Context) {
	s.mu.Lock()
	now := s.now()
	due := now.Sub(s.swept) >= sweepEvery
	if due {
		s.swept = now
	}
	s.mu.Unlock()
	if due {
		s.db.ExecContext(context.WithoutCancel(ctx), s.q.sweep, now.UnixMilli())
	}
}

func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}
