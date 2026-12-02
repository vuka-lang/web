package web

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live"
)

// feedRenders counts feed renders across every session, so a test can see
// a broadcast render once for a group instead of once per connection.
var feedRenders atomic.Int64

// feed is a live page that opts into shared broadcast renders: every
// session of one room promises the same render.
type feed struct {
	ui.Live
	Room string
	log  []string
}

func (f *feed) LiveSchema(l *ui.LiveSchema)   { l.Mount(f.mount) }
func (f *feed) mount(_ context.Context) error { f.Subscribe("feed:" + f.Room); return nil }
func (f *feed) BroadcastKey() string          { return f.Room }
func (f *feed) Update(m said)                 { f.log = append(f.log, m.Text) }
func (f *feed) Render() ui.Node {
	feedRenders.Add(1)
	return ui.El("main", nil, ui.Text(strings.Join(f.log, "|")))
}

// TestLiveBroadcastShared: one publish to several connections of a page
// with a BroadcastKey renders once, every connection's patch carries the
// change, and a page of another key is untouched (vuka-lang/ui#137).
func TestLiveBroadcastShared(t *testing.T) {
	// Verify mode renders every session to check the key's promise; the
	// render count below measures the production path.
	defer func(v bool) { live.Verify = v }(live.Verify)
	live.Verify = false
	app := liveApp()
	app.Live("/feed/{room}", &feed{})
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()

	joinV2 := func(path string) *websocket.Conn {
		t.Helper()
		_, tok := pageToken(t, srv, path)
		c, err := dial(t, srv, tok, nil)
		if err != nil {
			t.Fatal(err)
		}
		send(t, c, map[string]any{"type": "join", "ref": 1, "v": 2})
		if m := must(t, c); m.Type != live.Render || m.V != 2 {
			t.Fatalf("v2 join: %+v", m)
		}
		return c
	}
	var conns []*websocket.Conn
	for range 3 {
		conns = append(conns, joinV2("/feed/go"))
	}
	other := joinV2("/feed/rust")

	// The join leaves shadows undiffed; the first broadcast renders
	// privately, the second shares.
	app.hub.deliver("feed:go", said{"warm"})
	for _, c := range conns {
		must(t, c)
	}
	before := feedRenders.Load()
	app.hub.deliver("feed:go", said{"hi"})
	for i, c := range conns {
		m := must(t, c)
		if m.Type != live.PatchMsg || m.Ref != 0 {
			t.Fatalf("conn %d: %+v", i, m)
		}
		found := false
		for _, u := range m.Updates {
			if strings.Contains(u.HTML, "hi") {
				found = true
			}
		}
		for _, u := range m.Trees {
			if strings.Contains(string(u.Tree)+u.HTML, "hi") {
				found = true
			}
		}
		if !found {
			t.Fatalf("conn %d patch has no broadcast text: %+v", i, m)
		}
	}
	if m, err := recv(other, 200*time.Millisecond); err == nil {
		t.Fatalf("another room got %+v", m)
	}
	if n := feedRenders.Load() - before; n != 1 {
		t.Fatalf("the broadcast rendered %d times for 3 connections; want once", n)
	}
}
