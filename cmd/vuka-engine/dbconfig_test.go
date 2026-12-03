package main

import (
	"testing"
)

// A host declaring the db section owns [db] (#207): its vuka.toml's
// table resolves as the host's values, the url its database's — the one
// engine-run reads open too (#203).
func TestConfigHostDB(t *testing.T) {
	db := map[string]any{"section": "db", "fields": map[string]any{"url": "string", "pool_size": "int"},
		"defaults": map[string]any{"pool_size": 10}, "from": "vuka.db"}
	e := startConfigEngine(t, "[db]\nurl = \"sqlite:///app.db\"\n", []any{db}, []string{"--addr", freeAddr(t)})
	if e.readyErr != nil {
		t.Fatalf("ready: %v", e.readyErr)
	}
	sec, _ := e.ready.Config["db"].(map[string]any)
	if sec["url"] != "sqlite:///app.db" || sec["pool_size"] != float64(10) {
		t.Fatalf("[db]: %v", e.ready.Config)
	}
	e.stop(t)

	// the environment wins over the file, as for any section
	e = startConfigEngine(t, "[db]\nurl = \"sqlite:///app.db\"\n", []any{db}, []string{"--addr", freeAddr(t)}, "DB_URL=sqlite:///other.db")
	if e.readyErr != nil {
		t.Fatalf("ready: %v", e.readyErr)
	}
	if sec, _ := e.ready.Config["db"].(map[string]any); sec["url"] != "sqlite:///other.db" {
		t.Fatalf("[db] with DB_URL: %v", e.ready.Config)
	}
	e.stop(t)
}
