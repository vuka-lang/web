package hostengine

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/chrome"
)

// Page titles and the document head (#183), navigation and pushes from
// handlers (#184), over the real socket and in a browser: each page
// titled from its URL, its title following a navigation and a patch; the
// manifest's head and lang in the document; an event's result moving the
// page to another one, patching it, firing an event the window hears,
// reaching a push's Success; a URL a script mustn't load refused.

// calcChain is a push of Calc whose Success writes the result into #out:
// what a js node of vuka#632 renders for
// ui.JS.Push(Calc).Success(ui.JS.SetText("#out", ui.Result)), written
// here as the runtime's ops (the routed page's instance is c1).
const calcChain = `[["push",{"h":"c1:Calc","args":[],"on_ok":[["set_text",{"to":{"sel":"#out"},"text":{"$read":{"result":true}}}]]}]]`

func notesManifest() json.RawMessage {
	send := func(ev string) map[string]any { return map[string]any{"t": "send", "event": ev} }
	v := func(p ...string) map[string]any { return map[string]any{"t": "v", "p": p, "esc": "text"} }
	m := map[string]any{
		"v": 0, "name": "notes", "lang": "sw",
		"head": map[string]any{"s": []string{`<link rel="icon" href="/favicon.ico">`}, "d": []any{}},
		"layouts": []any{map[string]any{"name": "shell", "ir": map[string]any{
			"s": []string{`<div class="shell"><nav>`, `</nav><h1>`, `</h1>`, `</div>`},
			"d": []any{
				map[string]any{"t": "for", "over": []string{"$page", "crumbs"}, "as": "c", "tree": map[string]any{
					"s": []string{`<span class="crumb">`, `</span>`}, "d": []any{v("c", "Label")}}},
				v("$page", "title"),
				map[string]any{"t": "slot"},
			},
		}}},
		"routes": []any{
			map[string]any{"path": "/notes", "component": "List", "layouts": []string{"shell"}},
			map[string]any{"path": "/notes/{id}", "component": "Note", "layouts": []string{"shell"}},
		},
		"components": []any{
			map[string]any{
				"name": "List", "title": map[string]any{"lit": "Notes"},
				"ir": map[string]any{
					"s": []string{`<main><button class="save"`, `>save</button><button class="bad"`, `>bad</button><button class="ping"`,
						`>ping</button><button class="calc" data-vk-js-click="` + html.EscapeString(calcChain) + `">calc</button><p id="out"></p><p class="saved">`, `</p></main>`},
					"d": []any{send("Save"), send("Bad"), send("Ping"), v("saved")},
				},
				"state":  map[string]any{"saved": map[string]any{"kind": "int"}},
				"events": []string{"Bad", "Calc", "Ping", "Save"},
			},
			map[string]any{
				"name":   "Note",
				"title":  map[string]any{"cat": []any{map[string]any{"lit": "Note "}, map[string]any{"p": []string{"id"}}}},
				"crumbs": []any{map[string]any{"label": map[string]any{"lit": "Notes"}, "href": map[string]any{"lit": "/notes"}}, map[string]any{"label": map[string]any{"p": []string{"id"}}}},
				"ir": map[string]any{
					"s": []string{`<main><p class="text">`, `</p><button class="next"`, `>next</button></main>`},
					"d": []any{v("text"), send("Next")},
				},
				"state":  map[string]any{"id": map[string]any{"kind": "int", "url": "id"}, "text": map[string]any{"kind": "string"}},
				"events": []string{"Next"},
			},
		},
	}
	b, _ := json.Marshal(m)
	return b
}

func notesBehaviors() map[string]hosttest.Behavior {
	res := func(p host.Pushes) func(map[string]any, []any) (host.StateResult, error) {
		return func(st map[string]any, _ []any) (host.StateResult, error) {
			st["saved"] = float64(hosttest.Num(st["saved"]) + 1)
			return host.StateResult{State: st, Pushes: p}, nil
		}
	}
	return map[string]hosttest.Behavior{
		"List": {Results: map[string]func(map[string]any, []any) (host.StateResult, error){
			"Save": res(host.Pushes{Navigate: &host.Move{URL: "/notes/7"}}),
			"Bad":  res(host.Pushes{Navigate: &host.Move{URL: "javascript:alert(1)"}}),
			"Ping": res(host.Pushes{Events: []host.PushedEvent{{Name: "saved", Detail: map[string]any{"id": 7}}}}),
			"Calc": res(host.Pushes{Result: json.RawMessage(`42`)}),
		}},
		"Note": {
			Mount: func(st map[string]any, _ string) (map[string]any, []string, error) {
				st["text"] = "note " + js(st["id"])
				return st, nil, nil
			},
			Results: map[string]func(map[string]any, []any) (host.StateResult, error){
				"Next": func(st map[string]any, _ []any) (host.StateResult, error) {
					return host.StateResult{State: st, Pushes: host.Pushes{Patch: &host.Move{URL: "/notes/8"}}}, nil
				},
			},
		},
	}
}

// startNotes runs the notes app with the caps given.
func startNotes(t *testing.T, caps ...string) (string, *testHost, readyResult) {
	t.Helper()
	h := newTestHostOf(t, notesBehaviors())
	base, _, _, ready := startEngineReady(t, h, Config{}, map[string]any{"manifest": notesManifest(), "caps": caps})
	return base, h, ready
}

// recvRaw is the next message of c as JSON, its fields as sent.
func recvRaw(t *testing.T, c *websocket.Conn, ref int) map[string]any {
	t.Helper()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, b, err := c.Read(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if r, _ := m["ref"].(float64); int(r) == ref {
			return m
		}
	}
}

func TestEngineTitles(t *testing.T) {
	base, h, ready := startNotes(t, "update", "push")
	if js(ready.Caps) != `["update","push"]` {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	code, page := get(t, base+"/notes/7?x=1")
	for _, want := range []string{`<html lang="sw">`, `<title>Note 7</title><link rel="icon" href="/favicon.ico"></head>`,
		`<span class="crumb">Notes</span><span class="crumb">7</span>`, `<h1>Note 7</h1>`, `<p class="text">note 7</p>`} {
		if code != 200 || !strings.Contains(page, want) {
			t.Fatalf("GET /notes/7: %d, no %s in\n%s", code, want, page)
		}
	}
	if _, page = get(t, base+"/notes"); !strings.Contains(page, `<title>Notes</title>`) {
		t.Fatalf("GET /notes: %s", page)
	}

	// a patch: the reply titles the document with the new URL's title,
	// the page kept (update, no mount) and its header following it
	ws, _ := join(t, base, "/notes/7")
	h.Reset()
	send(t, ws, map[string]any{"type": "navigate", "ref": 2, "url": "/notes/8", "patch": true})
	m := recvRaw(t, ws, 2)
	if m["title"] != "Note 8" || m["error"] != nil || !strings.Contains(fmt.Sprint(m["updates"]), "<h1>Note 8</h1>") {
		t.Fatalf("patch: %s", js(m))
	}
	if got := methodsOf(h); got != "update" {
		t.Fatalf("calls %s", got)
	}
	// a navigation to another page: its title
	send(t, ws, map[string]any{"type": "navigate", "ref": 3, "url": "/notes"})
	if m = recvRaw(t, ws, 3); m["title"] != "Notes" {
		t.Fatalf("navigate: %s", js(m))
	}
}

func TestEnginePushes(t *testing.T) {
	base, h, _ := startNotes(t, "push")
	ws, page := join(t, base, "/notes")
	id := instanceID(t, page)
	event := func(ref int, name string) map[string]any {
		send(t, ws, map[string]any{"type": "event", "ref": ref, "target": id + ":" + name, "event": "click"})
		return recvRaw(t, ws, ref)
	}
	m := event(2, "Save")
	if m["error"] != nil || !strings.Contains(js(m["js"]), `[["navigate",{"href":"/notes/7"}]]`) {
		t.Fatalf("Save: %s", js(m))
	}
	// a URL a script mustn't load: the move dropped, as a Go handler's
	// redirect to one is; the call goes on, its state taken
	m = event(3, "Bad")
	if m["error"] != nil || m["js"] != nil {
		t.Fatalf("Bad: %s", js(m))
	}
	if m = event(4, "Ping"); !strings.Contains(js(m["js"]), `["dispatch",{"bubbles":true,"detail":{"id":7},"event":"saved"}]`) {
		t.Fatalf("Ping: %s", js(m))
	}
	if evs := h.CallsOf("event"); js(evs[2].State) != `{"saved":2}` { // Bad's state was taken
		t.Fatalf("the state Ping was given: %s", js(evs[2].State))
	}
	if m = event(5, "Calc"); js(m["result"]) != `{"value":"42"}` {
		t.Fatalf("Calc: %s", js(m))
	}

	// a host that didn't declare push: what its results push is dropped
	base, _, ready := startNotes(t, "update")
	if js(ready.Caps) != `["update"]` {
		t.Fatalf("caps %v", ready.Caps)
	}
	ws, page = join(t, base, "/notes")
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": instanceID(t, page) + ":Save", "event": "click"})
	if m = recvRaw(t, ws, 2); m["js"] != nil || m["error"] != nil {
		t.Fatalf("Save without the cap: %s", js(m))
	}
}

// The reference client: the browser runtime driving the pages — the
// title on load and on each move, the window hearing a pushed event, a
// push's Success getting the result, an event moving the page.
func TestEnginePushesBrowser(t *testing.T) {
	base, _, _ := startNotes(t, "update", "push")
	b := chrome.Launch(t)
	p := b.Open(base + "/notes")
	p.Wait(`document.title === "Notes"`)
	if err := p.Eval(`window.heard = null; window.addEventListener("saved", (e) => { window.heard = e.detail }); true`, nil); err != nil {
		t.Fatal(err)
	}
	p.Click(".ping")
	p.Wait(`window.heard && window.heard.id === 7`)
	p.Click(".calc")
	p.WaitText("#out", "42")
	p.WaitText(".saved", "2")
	// a URL a script mustn't load: the move dropped, the page staying; the
	// ping after it is answered after it
	p.Click(".bad")
	p.Click(".ping")
	p.WaitText(".saved", "4")
	var path string
	p.Eval(`location.pathname`, &path)
	if path != "/notes" {
		t.Fatalf("an unsafe URL moved the page to %s", path)
	}
	// save, then the detail page: navigated over the socket, titled
	p.Click(".save")
	p.Wait(`location.pathname === "/notes/7" && document.title === "Note 7"`)
	p.WaitText("h1", "Note 7")
	p.WaitText(".text", "note 7")
	// a patch from the server: the title follows the URL
	p.Click(".next")
	p.Wait(`location.pathname === "/notes/8" && document.title === "Note 8"`)
	p.WaitText("h1", "Note 8")
	p.Wait(`window.heard && window.heard.id === 7`) // the same document all along
}
