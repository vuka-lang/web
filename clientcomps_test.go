package web

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/uigen"
	"github.com/vuka-lang/web/v2/internal/testenv"
)

// ccTag is a client component the rows of ccList hold: what the compiler
// writes for one whose program carries its own markup (r), so the
// browser can make an instance (client-components.md §11).
type ccTag struct {
	Name string `json:"name"`
	Tone string `json:"tone"`
	on   ui.State[bool]
}

const ccTagSrc = `<span data-vk-c={uigen.ClientMount(ccTagProgram, t.Name, t.Tone, t.on)} class={uigen.ClientSpot(2, t.Tone)} hidden={uigen.ClientSpot(1, t.on.Get())}>{uigen.ClientSpot(0, t.Name)}<button onClick={uigen.Toggle(ui.JS, t.on)}>x</button></span>`

var ccTagProgram = uigen.ClientProgram(`{"v":1,"p":["name","tone"],"st":["on"],"h":[],"s":[["x",["p","name"]],["x",["st","on"]],["x",["p","tone"]]],"r":{"tpl":0,"h":[["m"],["x",2],["x",1],["x",0],["k",0]]}}`, ccTagSrc).View(func(in *uigen.ClientInputs) ui.Node {
	c := new(ccTag)
	uigen.ClientProps(in, c)
	uigen.ClientSetState(in, "on", &c.on)
	return c
})

func (t *ccTag) View() ui.Node {
	uigen.States(t)
	return ui.HTML(ccTagSrc, uigen.ClientMount(ccTagProgram, t.Name, t.Tone, t.on), uigen.ClientSpot(2, t.Tone), uigen.ClientSpot(1, t.on.Get()), uigen.ClientSpot(0, t.Name), uigen.Toggle(ui.JS, t.on))
}

func (t *ccTag) Render(ctx context.Context, w io.Writer) error { return t.View().Render(ctx, w) }

type ccRow struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// ccList: <ul>for _, r := range Rows { <li key={r.ID}><ccTag name={r.Name} tone="t"/></li> }</ul>
type ccList struct{ Rows []ccRow }

const ccRowSrc = `<li key={uigen.ClientHole(0, r.ID)} data-vk-key={uigen.ClientHole(1, r.ID)}>{uigen.ClientIn(vkScope, 1, &ccTag{Name: r.Name, Tone: "t"}, r.ID)}</li>`

var ccListProgram = uigen.ClientProgram(`{"v":1,"p":["Rows"],"st":[],"h":[],"s":[["for",["p","Rows"],null,"r#0",{"tpl":0,"h":[["h",[".",["l","r#0"],"id",0]],["h",[".",["l","r#0"],"id",0]],["c",1]]}],["comp",{"name":[".",["l","r#0"],"name",""]},[[".",["l","r#0"],"id",0]]]]}`, ccRowSrc)

func (l *ccList) View() ui.Node {
	scope := uigen.ClientScope()
	var lis []ui.Node
	for _, r := range l.Rows {
		lis = append(lis, ui.HTML(ccRowSrc, uigen.ClientHole(0, r.ID), uigen.ClientHole(1, r.ID), uigen.ClientIn(scope, 1, &ccTag{Name: r.Name, Tone: "t"}, r.ID)))
	}
	m := uigen.ClientMount(ccListProgram, scope, l.Rows, uigen.ClientProto(1, &ccTag{Tone: "t"}))
	return ui.HTML(`<ul id="m" data-vk-c={m}>{uigen.ClientFrame(0, lis)}</ul>`, m, uigen.ClientFrame(0, lis))
}

func (l *ccList) Render(ctx context.Context, w io.Writer) error { return l.View().Render(ctx, w) }

// The runtime makes client components inside frames: rows the browser
// creates, inner component and all, render as the server's render of the
// same inputs, keep their instances as the list moves, across a resume,
// and when the server renders them (node over dom.js).
func TestLiveJSClientComps(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		testenv.Needs(t, "no node")
	}
	lists := map[string][]int{"none": nil, "one": {1}, "two": {1, 2}, "three": {1, 2, 3}, "moved": {3, 1, 2}, "less": {1, 3}, "odd": {2, 7}}
	cases := map[string]string{}
	programs := map[string]string{}
	re := regexp.MustCompile(`&#34;c&#34;:&#34;([^&]+)&#34;`)
	for name, ids := range lists {
		l := &ccList{}
		for _, id := range ids {
			l.Rows = append(l.Rows, ccRow{id, "row <" + string(rune('a'+id)) + ">"})
		}
		html, err := ui.String(t.Context(), l)
		if err != nil {
			t.Fatal(err)
		}
		cases[name] = html
		for _, m := range re.FindAllStringSubmatch(html, -1) {
			if b, ok := ui.ClientProgram(m[1]); ok {
				programs[m[1]] = string(b)
			}
		}
	}
	b, _ := json.Marshal(map[string]any{"cases": cases, "programs": programs})
	file := filepath.Join(t.TempDir(), "cases.json")
	os.WriteFile(file, b, 0o644)
	out, err := exec.Command(node, "testdata/livejs/clientcomps.js", "live.js", file).CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
	t.Logf("%s", strings.TrimSpace(string(out)))
}
