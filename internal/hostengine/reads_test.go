package hostengine

import (
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
)

// The reads' pieces that need no database (#203): the end-to-end tests,
// over the real command and a SQLite file, are cmd/vuka-engine's.

func TestFormatSQL(t *testing.T) {
	parts, err := host.ParseSQL("select * from t where a = :a and b = :b or a = :a")
	if err != nil {
		t.Fatal(err)
	}
	if q, args := formatSQL(parts, "postgres"); q != "select * from t where a = $1 and b = $2 or a = $1" || strings.Join(args, ",") != "a,b" {
		t.Fatalf("postgres: %q %v", q, args)
	}
	for _, d := range []string{"sqlite", "mysql"} {
		if q, args := formatSQL(parts, d); q != "select * from t where a = ? and b = ? or a = ?" || strings.Join(args, ",") != "a,b,a" {
			t.Fatalf("%s: %q %v", d, q, args)
		}
	}
}

func TestParseDBURL(t *testing.T) {
	for _, tc := range []struct{ raw, dialect, driver, dsn, err string }{
		{raw: "sqlite:///app.db", dialect: "sqlite", driver: "sqlite", dsn: "/srv/app/app.db?_pragma=busy_timeout(5000)&_pragma=query_only(1)"},
		{raw: "sqlite:////abs/app.db", dialect: "sqlite", driver: "sqlite", dsn: "/abs/app.db?"},
		{raw: "sqlite+pysqlite:///app.db", dialect: "sqlite", driver: "sqlite", dsn: "/srv/app/app.db?"},
		{raw: "postgresql+psycopg://u:p@db:5432/shop?sslmode=disable", dialect: "postgres", driver: "pgx", dsn: "postgres://u:p@db:5432/shop?sslmode=disable"},
		{raw: "mysql://u:p@db/shop", dialect: "mysql", driver: "mysql", dsn: "u:p@tcp(db:3306)/shop?"},
		{raw: "mariadb://u@db:3307/shop?unix_socket=/tmp/m.sock", dialect: "mysql", driver: "mysql", dsn: "u@unix(/tmp/m.sock)/shop?"},
		{raw: "", err: "no database URL"},
		{raw: "oracle://x", err: "isn't a database URL"},
		{raw: "sqlite://:memory:", err: "in-memory SQLite database"},
		{raw: "sqlite:///a.db?mode=ro", err: "takes no ?settings"},
		{raw: "mysql://u:secret@db/shop?sslmode=x", err: "?sslmode= isn't a MySQL setting"},
		{raw: "mysql://u:secret@db/shop?charset=latin1", err: "utf8mb4, always"},
	} {
		u, err := parseDBURL(tc.raw, "/srv/app")
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) || strings.Contains(err.Error(), "secret") {
				t.Errorf("%s: %v, want %q", tc.raw, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.raw, err)
			continue
		}
		driver, dsn := u.driver(5e9)
		if u.dialect != tc.dialect || driver != tc.driver || !strings.HasPrefix(dsn, tc.dsn) {
			t.Errorf("%s: %s %s %s", tc.raw, u.dialect, driver, dsn)
		}
	}
	if got := redact("postgres://u:s3cret@db/x"); strings.Contains(got, "s3cret") {
		t.Fatalf("redact: %s", got)
	}
}

func TestToKind(t *testing.T) {
	for _, tc := range []struct {
		v    any
		k    host.Kind
		want any
	}{
		{float64(1), host.KindBool, true},
		{float64(0), host.KindBool, false},
		{"12.5", host.KindFloat, 12.5},
		{"7", host.KindInt, float64(7)},
		{float64(3), host.KindString, "3"},
		{nil, host.KindInt, nil},
		{"x", host.KindAny, "x"},
	} {
		got, err := toKind(tc.v, tc.k)
		if err != nil || got != tc.want {
			t.Errorf("%v as %s: %v, %v", tc.v, tc.k, got, err)
		}
	}
	for _, tc := range []struct {
		v any
		k host.Kind
	}{{float64(2), host.KindBool}, {1.5, host.KindInt}, {"x", host.KindStream}} {
		if _, err := toKind(tc.v, tc.k); err == nil {
			t.Errorf("%v as %s: no error", tc.v, tc.k)
		}
	}
	if sqlValue(float64(3)) != int64(3) || sqlValue(2.5) != 2.5 || sqlValue([]any{1.0}) != "[1]" {
		t.Fatal("sqlValue")
	}
}
