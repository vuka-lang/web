package hostengine

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx"
)

// The database URL of a host app's [db] (#203): the same URL its host
// opens with its own drivers — the Python SDK's vuka.db reads it by the
// same rules — so the engine and the host read one database.
//
//	sqlite:///app.db (relative to the app's folder), sqlite:////abs/app.db
//	postgres://user:pw@host:5432/name?sslmode=disable   (postgresql:// too)
//	mysql://user:pw@host:3306/name                      (mariadb:// too)
//
// A +driver suffix on the scheme is accepted and ignored.

type dbURL struct {
	dialect  string // sqlite, postgres, mysql
	redacted string // the URL, its password hidden: what errors show
	path     string // SQLite's file, absolute
	u        *url.URL
}

var dbSchemes = map[string]string{
	"sqlite": "sqlite", "postgres": "postgres", "postgresql": "postgres", "mysql": "mysql", "mariadb": "mysql",
}

// mysqlQuery is what a MySQL URL may carry: the Python SDK's settings.
var mysqlQuery = map[string]bool{"unix_socket": true, "connect_timeout": true, "ssl_ca": true, "ssl_cert": true, "ssl_key": true, "charset": true}

func parseDBURL(raw, base string) (*dbURL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("reads: no database URL: [db] url (DB_URL) names the database the reads run against")
	}
	scheme, rest, ok := strings.Cut(raw, ":")
	name, _, _ := strings.Cut(strings.ToLower(scheme), "+")
	dialect := dbSchemes[name]
	if !ok || dialect == "" {
		return nil, fmt.Errorf("reads: [db] url %q isn't a database URL: it starts sqlite://, postgres:// or mysql://", redact(raw))
	}
	if dialect == "sqlite" {
		p, q, _ := strings.Cut(rest, "?")
		if q != "" {
			return nil, fmt.Errorf("reads: [db] url %q: a SQLite URL takes no ?settings ([db] busy_timeout sets the wait)", raw)
		}
		p = strings.TrimPrefix(p, "//")
		if p == "" || p == ":memory:" || p == "/:memory:" {
			return nil, fmt.Errorf("reads: [db] url %q is an in-memory SQLite database, which only the host's process sees: the engine reads a database file", raw)
		}
		if strings.HasPrefix(p, "/") {
			p = p[1:] // sqlite:///relative.db, sqlite:////abs/path.db
		}
		if strings.HasPrefix(p, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				p = filepath.Join(home, p[2:])
			}
		}
		if !filepath.IsAbs(p) {
			if base == "" {
				base, _ = os.Getwd()
			}
			p = filepath.Join(base, p)
		}
		return &dbURL{dialect: dialect, redacted: raw, path: p}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("reads: [db] url %q: %v", redact(raw), err)
	}
	d := &dbURL{dialect: dialect, redacted: redact(raw), u: u}
	if dialect == "mysql" {
		for k := range u.Query() {
			if !mysqlQuery[k] {
				return nil, fmt.Errorf("reads: [db] url %s: ?%s= isn't a MySQL setting vuka passes on", d.redacted, k)
			}
		}
		if cs := u.Query().Get("charset"); cs != "" && !strings.EqualFold(cs, "utf8mb4") {
			return nil, fmt.Errorf("reads: [db] url %s: the connection's charset is utf8mb4, always", d.redacted)
		}
	}
	return d, nil
}

// redact hides a URL's password.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	if _, ok := u.User.Password(); !ok {
		return raw
	}
	u.User = url.UserPassword(u.User.Username(), "***")
	s := u.String()
	return strings.Replace(s, "%2A%2A%2A", "***", 1)
}

// driver is the database/sql driver and DSN the URL opens with. A SQLite
// connection is query-only: no read can write through it, whatever its
// SQL says.
func (d *dbURL) driver(busy time.Duration) (string, string) {
	switch d.dialect {
	case "sqlite":
		return "sqlite", d.path + fmt.Sprintf("?_pragma=busy_timeout(%d)&_pragma=query_only(1)", busy.Milliseconds())
	case "postgres":
		u := *d.u
		u.Scheme = "postgres"
		return "pgx", u.String()
	}
	c := mysql.NewConfig()
	c.User = d.u.User.Username()
	c.Passwd, _ = d.u.User.Password()
	c.DBName = strings.TrimPrefix(d.u.Path, "/")
	q := d.u.Query()
	if s := q.Get("unix_socket"); s != "" {
		c.Net, c.Addr = "unix", s
	} else {
		host, port := d.u.Hostname(), d.u.Port()
		if host == "" {
			host = "localhost"
		}
		if port == "" {
			port = "3306"
		}
		c.Net, c.Addr = "tcp", net.JoinHostPort(host, port)
	}
	c.Params = map[string]string{"charset": "utf8mb4"}
	if s := q.Get("connect_timeout"); s != "" {
		if n, err := time.ParseDuration(s + "s"); err == nil {
			c.Timeout = n
		}
	}
	if q.Get("ssl_ca") != "" || q.Get("ssl_cert") != "" {
		tc := &tls.Config{ServerName: d.u.Hostname()}
		if ca, err := os.ReadFile(q.Get("ssl_ca")); err == nil {
			tc.RootCAs = x509.NewCertPool()
			tc.RootCAs.AppendCertsFromPEM(ca)
		}
		if cert, err := tls.LoadX509KeyPair(q.Get("ssl_cert"), q.Get("ssl_key")); err == nil {
			tc.Certificates = []tls.Certificate{cert}
		}
		c.TLS = tc
	}
	return "mysql", c.FormatDSN()
}

func dirOf(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Dir(p)
	}
	return filepath.Dir(abs)
}

// openDB is sql.Open with the missing-driver case said plainly: the engine
// links no SQLite driver of its own (the host program may link another
// under the same name), so a SQLite URL needs one registered —
// github.com/vuka-lang/web/v2/engine/sqlite is vuka's, a host's own under
// "sqlite" serves as well.
func openDB(driver, dsn string) (*sql.DB, error) {
	if !slices.Contains(sql.Drivers(), driver) {
		if driver == "sqlite" {
			return nil, fmt.Errorf("no \"sqlite\" database driver is linked: import _ \"github.com/vuka-lang/web/v2/engine/sqlite\", or register the program's own under that name")
		}
		return nil, fmt.Errorf("no %q database driver is linked", driver)
	}
	return sql.Open(driver, dsn)
}
