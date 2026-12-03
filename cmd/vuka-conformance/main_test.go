package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRun(t *testing.T) {
	if code := run([]string{"list"}); code != 0 {
		t.Fatalf("list: %d", code)
	}
	if code := run([]string{"-ref", "-run", "counter/events"}); code != 0 {
		t.Fatalf("-ref: %d", code)
	}
	if code := run(nil); code != 2 {
		t.Fatalf("no host: %d, want 2", code)
	}
	dir := t.TempDir()
	if code := run([]string{"corpus", dir}); code != 0 {
		t.Fatalf("corpus: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "corpus", "counter.json")); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"list", "-corpus", dir}); code != 0 {
		t.Fatalf("list -corpus: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "FORMAT.md")); err != nil {
		t.Fatal(err)
	}
}
