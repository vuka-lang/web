package engine_test

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/engine"
)

// canHost is a page listing records, asked "may the visitor update it?"
// per record (ctx.can(ability, record), the can call), and a form page a
// redirect brought errors and old input to (MountResult's Errors and Old).
type canHost struct{ echoHost }

func (canHost) Mount(ctx context.Context, req host.MountRequest) (host.MountResult, error) {
	res := host.MountResult{State: map[string]any{
		"orders": []any{map[string]any{"id": 1, "owner": "7"}, map[string]any{"id": 2, "owner": "8"}},
	}}
	res.Errors = map[string][]string{"title": {"The title field is required."}}
	res.Old = map[string]any{"title": "", "note": "kept text"}
	return res, nil
}

func (canHost) Can(ctx context.Context, req host.CanRequest) (host.CanResult, error) {
	rec, _ := req.Record.(map[string]any)
	return host.CanResult{Allowed: req.Ability == "update" && rec["owner"] == "7"}, nil
}

func canManifest(t *testing.T) []byte {
	t.Helper()
	m := `{"v":0,"name":"app","routes":[{"path":"/","component":"C"}],"components":[{"name":"C","state":{"orders":{"kind":"any"}},"events":["Save"],
	  "ir":{"s":["<main><ul>","</ul><form","><input name=\"title\"><textarea name=\"note\"></textarea></form></main>"],"d":[
	    {"t":"for","over":["orders"],"as":"o","tree":{"s":["<li>","","</li>"],"d":[{"t":"v","p":["o","id"],"esc":"text"},
	      {"t":"if","c":{"op":"can","args":[{"lit":"update"},{"p":["o"]}]},"then":{"s":["<a>edit</a>"],"d":[]},"else":null}]}},
	    {"t":"submit","event":"Save","on":"submit"}]}}]}`
	if !json.Valid([]byte(m)) {
		t.Fatal("manifest")
	}
	return []byte(m)
}

func page(t *testing.T, cfg engine.Config) string {
	t.Helper()
	cfg.Manifest, cfg.Host, cfg.Log = canManifest(t), canHost{}, log.New(io.Discard, "", 0)
	e, err := engine.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close(context.Background())
	srv := httptest.NewServer(e.Handler())
	defer srv.Close()
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("%d\n%s", res.StatusCode, body)
	}
	return string(body)
}

func TestCanOfARecordAndMountFeedback(t *testing.T) {
	for _, frames := range []bool{false, true} {
		got := page(t, engine.Config{Frames: frames, Caps: []string{"form_errors"}})
		for _, w := range []string{
			"<li>1<a>edit</a></li>", "<li>2</li>",
			`The title field is required.`, `<input name="title" value="" id=`, `>kept text</textarea>`,
		} {
			if !strings.Contains(got, w) {
				t.Errorf("frames=%v: missing %s\n%s", frames, w, got)
			}
		}
		if strings.Contains(got, "<li>2<a>") {
			t.Errorf("frames=%v: a record the policy refuses got the ability\n%s", frames, got)
		}
	}
}

// Over frames, a host that didn't declare form_errors has the errors and
// old input of its mount dropped, as an event's are.
func TestMountFeedbackNeedsTheCap(t *testing.T) {
	got := page(t, engine.Config{Frames: true})
	if strings.Contains(got, "title field is required") || strings.Contains(got, "kept text") {
		t.Fatalf("feedback without the cap\n%s", got)
	}
}
