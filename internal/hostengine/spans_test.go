package hostengine

import (
	"context"
	"net/http"
	"time"

	"encoding/json"
	"github.com/coder/websocket"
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

// A click over the live socket is a message of the page's record: the host
// calls it makes are spans of that message, as the page's own are.
func TestHostEventIsAToolbarSpan(t *testing.T) {
	web.ToolbarInTests(true)
	t.Cleanup(func() { web.ToolbarInTests(false) })
	h := newTestHostOf(t, notesBehaviors())
	base, _, _, _ := startEngineReady(t, h, Config{Dev: true}, map[string]any{"manifest": notesManifest(), "caps": []string{"update", "push"}})
	_, doc := get(t, base+"/notes")
	tag := toolbarTag.FindStringSubmatch(doc)
	tok := tokenRe.FindStringSubmatch(doc)
	if tag == nil || tok == nil {
		t.Fatalf("no toolbar or token on the page:\n%s", doc)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/_vuka/live?t="+tok[1]+"&tb="+tag[1], &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	send(t, ws, map[string]any{"type": "join", "ref": 1})
	r := must(t, ws)
	id := instanceID(t, r.HTML)
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":Save", "event": "click"})
	recvRaw(t, ws, 2)
	_, rec := get(t, base+"/_vuka/toolbar/r/"+tag[1]+"?panels")
	var out map[string]any
	if err := json.Unmarshal([]byte(rec), &out); err != nil {
		t.Fatalf("%v\n%s", err, rec)
	}
	html, _ := out["html"].(string)
	if !strings.Contains(html, "host</span> event Save") {
		t.Fatalf("no event span on the page's record:\n%.3000s", html)
	}
}
