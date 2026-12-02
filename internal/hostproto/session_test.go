package hostproto

import (
	"reflect"
	"testing"
)

func TestParseCapsSession(t *testing.T) {
	if c := ParseCaps([]string{"session", "update"}); c != (Caps{Update: true, Session: true}) || !reflect.DeepEqual(c.List(), []string{"update", "session"}) {
		t.Fatalf("caps %+v %v", c, c.List())
	}
}
