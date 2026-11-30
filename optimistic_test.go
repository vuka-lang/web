package web

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/web/v2/internal/testenv"
)

// The runtime's pending layer (ui.JS.Optimistic's effects), in node over a
// small DOM.
func TestLiveJSOptimistic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	out, err := exec.Command(node, "testdata/livejs/optimistic.js", "live.js").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}

// The browser applies an effect as ui.ApplyEffects does: the same props
// from the same effects, across each op and the paths that reach nothing.
func TestEffectsCoherence(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	type row struct {
		ID   int     `json:"ID"`
		Name string  `json:"Name"`
		Done bool    `json:"Done"`
		Qty  float64 `json:"Qty"`
	}
	props := map[string]any{
		"Count": 2, "Open": false, "Title": "orders", "Tags": []string{"a"},
		"Rows":  []row{{1, "a", false, 1}, {7, "b", true, 2.5}, {9, "c", false, 0}},
		"Owner": map[string]any{"Name": "Ann", "Roles": []string{"admin"}},
		"Tasks": []map[string]any{{"meta": map[string]any{"id": 1}, "done": false}, {"meta": map[string]any{"id": 7}, "done": true}, {"done": false}},
	}
	p := ui.Prop
	cases := [][]ui.Effect{
		{p("Count").Add(1)},
		{p("Count").Add(-2.5), p("Count").Add(0.5)},
		{p("Open").Toggle(), p("Open").Toggle(), p("Open").Toggle()},
		{p("Title").Set("users"), p("Title").Set(nil)},
		{p("Rows", ui.Item("ID", 7), "Done").Set(false), p("Rows", ui.Item("ID", 9), "Qty").Add(3)},
		{p("Rows", 0).Remove(), p("Rows", 0).Remove()},
		{p("Rows", ui.Item("ID", 7)).Remove(), p("Rows").Append(row{ID: 11, Name: "d"}), p("Rows").Prepend(row{ID: 0})},
		{p("Rows", ui.Item("Name", "c"), "Name").Set("C")},
		{p("Owner", "Roles").Append("ops"), p("Owner", "Name").Remove()},
		{p("Tags").Prepend("z"), p("Tags", 1).Set("y")},
		{p("Seen").Add(1), p("New").Toggle(), p("List").Append(1)},
		// reaching nothing, or a value of another kind: no change
		{p("Rows", ui.Item("ID", 3), "Done").Set(true), p("Rows", 9).Remove(), p("Rows", -1).Set(1)},
		{p("Title").Add(1), p("Count").Toggle(), p("Title").Append("x"), p("Owner", "Name", "x").Set(1)},
		{p("Missing").Remove(), p("Missing", "deep").Set(1)},
		{p("Rows", ui.Item("ID", nil), "Done").Set(true)},
		// a key path: an item keyed by a nested field
		{p("Tasks", ui.ItemAt([]string{"meta", "id"}, 7), "done").Toggle(), p("Tasks", ui.ItemAt([]string{"meta", "id"}, 1)).Remove()},
		{p("Tasks", ui.ItemAt([]string{"meta"}, map[string]any{"id": 7}), "done").Set(false), p("Tasks", ui.ItemAt([]string{"meta", "nope"}, nil), "done").Set(1)},
		{p("Tasks", ui.ItemAt([]string{"meta", "id"}, 7), "tags").Append("x"), p("Rows", ui.ItemAt([]string{"ID"}, 9), "Qty").Add(1)},
	}
	var in [][2]any
	var want []any
	for _, effs := range cases {
		in = append(in, [2]any{props, effs})
		got, err := ui.ApplyEffects(props, effs...)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, got)
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "cases.json")
	if err := os.WriteFile(f, b, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, "testdata/livejs/optimistic.js", "live.js", f).CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(got) != len(want) {
		t.Fatalf("%d results, want %d", len(got), len(want))
	}
	for i := range want {
		g, _ := json.Marshal(got[i])
		w, _ := json.Marshal(want[i])
		if string(g) != string(w) {
			effs, _ := json.Marshal(cases[i])
			t.Errorf("%s:\n browser %s\n Go      %s", effs, g, w)
		}
	}
}
