package hostengine

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/web/v2"
)

var toolbarTag = regexp.MustCompile(`data-vk-toolbar="([^"]+)"`)

// Under Dev, every call the engine makes of the host is a span on the
// request's toolbar Timeline: a real host page's load shows its mount.
func TestHostCallsAreToolbarSpans(t *testing.T) {
	web.ToolbarInTests(true)
	t.Cleanup(func() { web.ToolbarInTests(false) })
	h := newTestHostOf(t, notesBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{Dev: true}, map[string]any{"manifest": notesManifest(), "caps": []string{"update"}})
	code, page := get(t, base+"/notes/7")
	m := toolbarTag.FindStringSubmatch(page)
	if code != 200 || m == nil {
		t.Fatalf("GET /notes/7: %d, no toolbar:\n%s", code, page)
	}
	_, rec := get(t, base+"/_vuka/toolbar/r/"+m[1]+"?panels")
	var out map[string]any
	if err := json.Unmarshal([]byte(rec), &out); err != nil {
		t.Fatalf("%v\n%s", err, rec)
	}
	html, _ := out["html"].(string)
	for _, want := range []string{`<span class="kind">host</span> mount Note`} {
		if !strings.Contains(html, want) {
			t.Fatalf("the Timeline lacks %q:\n%s", want, html)
		}
	}
}
