package hostengine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host/hosttest"
)

func staticManifest() json.RawMessage {
	m := map[string]any{
		"v": 0, "name": "reports",
		"routes": []any{
			map[string]any{"path": "/report", "component": "Report"},
			map[string]any{"path": "/live", "component": "Live"},
		},
		"components": []any{
			map[string]any{
				"name": "Report", "live": false,
				"ir":    map[string]any{"s": []string{"<main><h1>", "</h1></main>"}, "d": []any{map[string]any{"t": "v", "p": []string{"title"}, "esc": "text"}}},
				"state": map[string]any{"title": map[string]any{"kind": "string"}}, "events": []string{},
			},
			map[string]any{
				"name":  "Live",
				"ir":    map[string]any{"s": []string{"<main>live</main>"}, "d": []any{}},
				"state": map[string]any{}, "events": []string{},
			},
		},
	}
	b, _ := json.Marshal(m)
	return b
}

// A non-live page is a document: the host mounts it for the request and lets
// it go, and the response carries no token, runtime or instance id; a live
// page beside it still does.
func TestNonLivePageIsADocument(t *testing.T) {
	h := newTestHostOf(t, map[string]hosttest.Behavior{
		"Report": {Mount: func(st map[string]any, _ string) (map[string]any, []string, error) {
			return map[string]any{"title": "Q4"}, nil, nil
		}},
		"Live": {},
	})
	base, _, _, _ := startEngineReady(t, h, Config{}, map[string]any{"manifest": staticManifest(), "caps": []string{}})
	code, page := get(t, base+"/report")
	if code != 200 || !strings.Contains(page, "<main><h1>Q4</h1></main>") {
		t.Fatalf("GET /report: %d\n%s", code, page)
	}
	for _, no := range []string{"data-vk-token", "data-vk-id", "live.js"} {
		if strings.Contains(page, no) {
			t.Fatalf("a document carries no %s:\n%s", no, page)
		}
	}
	waitFor(t, "the mount and the unmount of the document", func() bool { return methodsOf(h) == "mount,unmount" })
	if _, live := get(t, base+"/live"); !strings.Contains(live, "data-vk-token") {
		t.Fatalf("a live page still joins:\n%s", live)
	}
}
