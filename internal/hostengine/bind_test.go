package hostengine

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// Element reads and bound fields (vuka-lang/vuka#639), over the real
// socket: a bound field's writes are the engine's — no host call without
// on_change, one change call per write with it, under the "bind" cap —
// and element reads reach the host among an event's args.

const searchManifest = `{
  "v": 0,
  "name": "app",
  "routes": [{"path": "/", "component": "Search"}],
  "components": [{
    "name": "Search",
    "ir": {
      "s": ["<main><input class=\"q\"", "><ul>", "</ul><button class=\"pick\" data-id=\"7\"", ">pick</button><p class=\"picked\">", "</p></main>"],
      "d": [
        {"t": "bindvalue", "field": "q"},
        {"t": "for", "over": ["shown"], "as": "it", "tree": {"s": ["<li>", "</li>"], "d": [{"t": "v", "p": ["it"], "esc": "text"}]}},
        {"t": "send", "event": "Pick", "args": [{"el": {"attr": "data-id"}}, {"el": "value"}]},
        {"t": "v", "p": ["picked"], "esc": "text"}
      ]
    },
    "state": {
      "q": {"kind": "string", "url": "q", "bind": {"debounce": 300}},
      "shown": {"kind": "any"},
      "picked": {"kind": "any"}
    },
    "events": ["Pick"]%ONCHANGE%
  }]
}`

var searchFruits = []string{"apple", "apricot", "banana", "cherry"}

func searchHost(t *testing.T, onChange bool) (*testHost, string) {
	t.Helper()
	shown := func(st map[string]any) map[string]any {
		q, _ := st["q"].(string)
		out := []any{}
		for _, f := range searchFruits {
			if strings.HasPrefix(f, q) {
				out = append(out, f)
			}
		}
		st["shown"] = out
		return st
	}
	bs := map[string]hosttest.Behavior{"Search": {
		Mount: func(st map[string]any, _ string) (map[string]any, []string, error) { return shown(st), nil, nil },
		Events: map[string]func(map[string]any, []any) (map[string]any, error){"Pick": func(st map[string]any, args []any) (map[string]any, error) {
			st["picked"] = args
			return st, nil
		}},
	}}
	ch := hosttest.NewChanging(bs, map[string]hosttest.ChangeFunc{"Search": func(st map[string]any, _ []string) (map[string]any, error) { return shown(st), nil }})
	dir, err := os.MkdirTemp("", "vkb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	h := &testHost{Fake: ch.Fake, sock: filepath.Join(dir, "host.sock"), conn: make(chan *hostproto.Conn, 1)}
	ln, err := net.Listen("unix", h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		pc := hostproto.New(c, hostproto.Serve(ch))
		t.Cleanup(func() { pc.Close() })
		h.conn <- pc
	}()
	src := strings.Replace(searchManifest, "%ONCHANGE%", map[bool]string{false: "", true: `, "on_change": true`}[onChange], 1)
	p := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return h, p
}

func TestEngineBindNoHostCalls(t *testing.T) {
	h, mf := searchHost(t, false)
	base, _, _, ready := startEngineReady(t, h, Config{Manifest: mf}, map[string]any{"caps": []string{"update", "resubscribe"}})
	if !reflect.DeepEqual(ready.Caps, []string{"update", "resubscribe"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	ws, html := join(t, base, "/")
	id := instanceID(t, html)
	if want := `data-vk-js-input="[[&#34;debounce&#34;,{&#34;ms&#34;:300}],[&#34;push&#34;,{&#34;h&#34;:&#34;` + id + `:vkbind.q&#34;}]]"`; !strings.Contains(html, want) {
		t.Fatalf("no binding %s in\n%s", want, html)
	}
	h.Reset()
	for i, v := range []string{"a", "ap", "apr"} {
		send(t, ws, map[string]any{"type": "event", "ref": 2 + i, "target": id + ":vkbind.q", "event": "input", "value": v})
		m := must(t, ws)
		if m.Error != "" || len(m.Updates) != 1 || !strings.Contains(m.Updates[0].HTML, `value="`+v+`"`) {
			t.Fatalf("write %q: %+v", v, m)
		}
		// the write moved the address (?q=…): the browser's patch of it
		// is the page's own move, which the socket answers with no call
		if len(m.JS) == 0 {
			t.Fatalf("write %q wrote no address: %+v", v, m)
		}
		if m := navigate(t, ws, 100+i, "/?q="+v); m.Error != "" || m.Type == live.Redirect {
			t.Fatalf("the address patch: %+v", m)
		}
	}
	if calls := h.Calls(); len(calls) != 0 {
		t.Fatalf("the host was called %d times: %s", len(calls), methodsOf(h))
	}
	// the next host call sees the writes; element reads are its args
	send(t, ws, map[string]any{"type": "event", "ref": 9, "target": id + ":Pick", "event": "click", "args": []any{"7", "apr"}})
	if m := must(t, ws); m.Error != "" || !strings.Contains(m.Updates[0].HTML, `<p class="picked">[&#34;7&#34;,&#34;apr&#34;]</p>`) {
		t.Fatalf("Pick: %+v", m)
	}
	if ev := h.CallsOf("event"); len(ev) != 1 || ev[0].State["q"] != "apr" {
		t.Fatalf("event %+v", ev)
	}
	if !strings.Contains(html, `{&#34;$read&#34;:{&#34;attr&#34;:&#34;data-id&#34;}},{&#34;$read&#34;:{&#34;value&#34;:true}}`) {
		t.Fatalf("no read markers in\n%s", html)
	}
}

func TestEngineBindOnChange(t *testing.T) {
	h, mf := searchHost(t, true)
	base, _, _, ready := startEngineReady(t, h, Config{Manifest: mf}, map[string]any{"caps": []string{"update", "resubscribe", "bind"}})
	if !reflect.DeepEqual(ready.Caps, []string{"update", "resubscribe", "bind"}) {
		t.Fatalf("ready's caps %v", ready.Caps)
	}
	ws, html := join(t, base, "/")
	id := instanceID(t, html)
	h.Reset()
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":vkbind.q", "event": "input", "value": "ap"})
	m := must(t, ws)
	if m.Error != "" || !strings.Contains(m.Updates[0].HTML, "<ul><li>apple</li><li>apricot</li></ul>") {
		t.Fatalf("write: %+v", m)
	}
	navigate(t, ws, 3, "/?q=ap")
	calls := h.Calls()
	if len(calls) != 1 || calls[0].Method != "change" || !reflect.DeepEqual(calls[0].Args, []any{"q"}) || calls[0].State["q"] != "ap" {
		t.Fatalf("calls %s: %+v", methodsOf(h), calls)
	}
}

// With the session cap the change call passes through the engine's
// visitor bridge too.
func TestEngineBindOnChangeSession(t *testing.T) {
	h, mf := searchHost(t, true)
	base, _, _, _ := startEngineReady(t, h, Config{Manifest: mf}, map[string]any{"caps": []string{"update", "resubscribe", "bind", "session"}})
	ws, html := join(t, base, "/")
	id := instanceID(t, html)
	h.Reset()
	send(t, ws, map[string]any{"type": "event", "ref": 2, "target": id + ":vkbind.q", "event": "input", "value": "ap"})
	if m := must(t, ws); m.Error != "" || !strings.Contains(m.Updates[0].HTML, "<ul><li>apple</li><li>apricot</li></ul>") {
		t.Fatalf("write: %+v", m)
	}
	if calls := h.CallsOf("change"); len(calls) != 1 {
		t.Fatalf("change calls %s", methodsOf(h))
	}
}

// A manifest declaring on_change from a host without the cap fails ready.
func TestEngineBindNeedsCap(t *testing.T) {
	h, mf := searchHost(t, true)
	cfg := Config{HostSock: h.sock, Addr: "127.0.0.1:0", Manifest: mf, Log: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), cfg) }()
	pc := <-h.conn
	err := pc.Call(context.Background(), "ready", map[string]any{"caps": []string{"update"}}, nil)
	var he *host.Error
	if !errors.As(err, &he) || he.Code != "ready_failed" || !strings.Contains(he.Message, `component Search declares on_change, and the host didn't declare the "bind" cap`) {
		t.Fatalf("got %v", err)
	}
	<-done
}
