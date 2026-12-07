package hostengine

import (
	"strings"
	"testing"
)

func TestOpenDBNamesAMissingDriver(t *testing.T) {
	if _, err := openDB("nosuch", ""); err == nil || !strings.Contains(err.Error(), `no "nosuch" database driver`) {
		t.Fatalf("openDB: %v", err)
	}
}
