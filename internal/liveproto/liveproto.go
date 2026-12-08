// Package liveproto is the seam between the web framework's live transport
// and the Vuka live session it drives: a Session speaks the protocol version
// its page joined with (v1: HTML, v2: render trees) and answers each client
// message with the message to send back.
package liveproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/vuka-lang/ui/v2"
	"github.com/vuka-lang/ui/v2/live"
)

// Session is one connected page's live session.
type Session interface {
	Join(ref int) any               // the page's render, or an error message
	Event(m live.ClientMessage) any // the reply to an event
	InfoBatch(ms []Message) any     // what broadcasts, delivered in order and rendered once, changed; nil when nothing
	Topics() []string               // the topics its instances subscribe to
	Close()
	// Navigate makes rt's page the session's (live.Session.Navigate): the
	// reply to the navigate message ref, carrying url, and whether it is a
	// patch (not an error).
	Navigate(ref int, url string, rt live.Route, patch bool) (any, bool)
}

// Message is a broadcast: a topic and what was sent to it.
type Message struct {
	Topic string
	Msg   any
}

// Render is a page's render function.
type Render = func(context.Context) ui.Node

// V2 replaces the Vuka session for v2 joins when set (a test's stand-in).
var V2 func(ctx context.Context, render Render) Session

// New is the session of a page that joined asking for protocol version v,
// with the v2 extensions ext. The Vuka session answers in the newest
// version both speak: a session that predates v2 ignores the request and
// renders in v1, which the page follows; one that predates an extension
// ignores it.
func New(ctx context.Context, render Render, v int, ext ...string) Session {
	if v >= 2 && V2 != nil {
		return V2(ctx, render)
	}
	return native{live.NewSession(ctx, render), v, ext}
}

// Adopt is the session of a page whose HTTP render's live session was kept
// for its connection (live.Session.Adopt): its instances, mounted by the
// render, serve the join without mounting again, speaking protocol version
// v. ctx and render replace the finished render request's.
func Adopt(s *live.Session, ctx context.Context, render Render, v int, ext ...string) (Session, error) {
	if err := s.Adopt(ctx, render); err != nil {
		return nil, err
	}
	return native{s, v, ext}, nil
}

type native struct {
	s   *live.Session
	v   int
	ext []string
}

// Join goes through the session's JSON so that the version and the
// extensions travel with the join whether or not this Vuka's ClientMessage
// has fields for them.
func (x native) Join(ref int) any {
	join := map[string]any{"type": live.Join, "ref": ref, "v": max(x.v, 1)}
	if len(x.ext) > 0 {
		join["ext"] = x.ext
	}
	b, _ := json.Marshal(join)
	var m live.ServerMessage
	if err := json.Unmarshal(x.s.HandleJSON(b), &m); err != nil {
		return live.ServerMessage{Type: live.Error, Ref: ref, Error: "live: " + err.Error()}
	}
	return m
}

// Sleeper is a page's session put to sleep (Sleep): what Wake needs to make
// it again, for the bytes it takes.
type Sleeper struct {
	h   *live.Hibernation
	v   int
	ext []string
}

// Sleep puts s to sleep when it can be: the error says why not, and s is then
// as it was. A session of another kind (a stand-in, a v1 page) isn't put to
// sleep.
func Sleep(s Session) (*Sleeper, error) {
	x, ok := s.(native)
	if !ok || x.v < 2 {
		return nil, errors.New("not a protocol v2 session of the live runtime")
	}
	h, err := x.s.Hibernate()
	if err != nil {
		return nil, err
	}
	return &Sleeper{h, x.v, x.ext}, nil
}

// Wake is the session the sleeper was made from, rendered once, as the page
// shows it.
func (z *Sleeper) Wake() (Session, error) {
	s, err := live.Wake(z.h, nil, nil)
	if err != nil {
		return nil, err
	}
	return native{s, z.v, z.ext}, nil
}

// Topics is what the sleeping page's components subscribe to.
func (z *Sleeper) Topics() []string { return z.h.Topics() }

// Size is the bytes the sleeper holds, the trees the browser shows apart.
func (z *Sleeper) Size() int { return z.h.Size() }

// Release ends a page that is asleep.
func (z *Sleeper) Release() { z.h.Release() }

// Native reports whether the Vuka live session speaks protocol v2.
func Native() bool {
	x := native{live.NewSession(context.Background(), func(context.Context) ui.Node { return ui.Text("") }), 2, nil}
	defer x.Close()
	b, _ := json.Marshal(x.Join(1))
	return bytes.Contains(b, []byte(`"trees"`))
}

// SetShared sets the shared components the page may show (live.Session.SetShared).
func (x native) SetShared(set *live.SharedSet, links live.SharedLinks) { x.s.SetShared(set, links) }

func (x native) Event(m live.ClientMessage) any { return x.s.Handle(m) }

// HTML is the page's HTML as last rendered (live.Session.HTML).
func (x native) HTML() string { return x.s.HTML() }

// Trim releases what the session can rebuild, when this Vuka's session can
// (live.Session.Trim).
func (x native) Trim() {
	if t, ok := any(x.s).(interface{ Trim() }); ok {
		t.Trim()
	}
}

// Handler is the function an event's target names, when this Vuka's
// session says (live.Session.Handler); nil otherwise.
func (x native) Handler(target string) any {
	if h, ok := any(x.s).(interface{ Handler(string) any }); ok {
		return h.Handler(target)
	}
	return nil
}

// Component is the component an event's target belongs to, when this
// Vuka's session says (live.Session.Component); nil otherwise.
func (x native) Component(target string) ui.Stateful {
	if c, ok := any(x.s).(interface{ Component(string) ui.Stateful }); ok {
		return c.Component(target)
	}
	return nil
}

// SetErrorText sets the text the browser gets for an error
// (live.Session.SetErrorText).
func (x native) SetErrorText(text func(error) string) { x.s.SetErrorText(text) }

// Deferred starts the deferred loads of the session's pages backed by their
// islands (live.Session.Deferred).
func (x native) Deferred() []*ui.DeferredLoad { return x.s.Deferred() }

// DeferredSeen starts the deferred groups loading when seen that groups
// names (live.Session.DeferredSeen), when this Vuka's session has them;
// nil otherwise.
func (x native) DeferredSeen(groups []string) []*ui.DeferredLoad {
	if s, ok := any(x.s).(interface {
		DeferredSeen([]string) []*ui.DeferredLoad
	}); ok {
		return s.DeferredSeen(groups)
	}
	return nil
}

// Loaded is what a deferred load changed (live.Session.Loaded); nil when
// nothing.
func (x native) Loaded(d *ui.DeferredLoad) any {
	p, err := x.s.Loaded(d)
	switch {
	case err != nil:
		return live.ServerMessage{Type: live.Error, Error: x.s.ErrorText(err)}
	case !empty(p):
		return live.PatchMessage(0, p)
	}
	return nil
}

// URLParams are the query parameters the page's components keep in the address.
func (x native) URLParams() map[string]bool { return x.s.URLParams() }

func (x native) Topics() []string { return x.s.Topics() }
func (x native) Close()           { x.s.Close() }

func (x native) Navigate(ref int, url string, rt live.Route, patch bool) (any, bool) {
	p, err := x.s.Navigate(rt, patch)
	if err != nil {
		return live.ServerMessage{Type: live.Error, Ref: ref, Error: x.s.ErrorText(err)}, false
	}
	m := live.PatchMessage(ref, p)
	m.URL = url
	return m, true
}

// Ahead is a session that rendered a page ahead of a navigation
// (live.Session.RenderAhead), for NavigateFrom to take what it mounted. A
// render that fails closes it and returns the error.
func Ahead(ctx context.Context, render Render) (*live.Session, error) {
	s := live.NewSession(ctx, render)
	if err := s.RenderAhead(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// NavigateFrom is Navigate taking the instances ahead mounted instead of
// mounting them again (live.Session.NavigateFrom). Ahead is closed when it
// returns, whatever the outcome.
func (x native) NavigateFrom(ref int, url string, rt live.Route, ahead *live.Session, patch bool) (any, bool) {
	p, err := x.s.NavigateFrom(rt, ahead, patch)
	if err != nil {
		return live.ServerMessage{Type: live.Error, Ref: ref, Error: x.s.ErrorText(err)}, false
	}
	m := live.PatchMessage(ref, p)
	m.URL = url
	return m, true
}

func (x native) InfoBatch(ms []Message) any {
	p, err := x.s.InfoBatch(deliveries(ms))
	return x.infoReply(p, err)
}

// SharedBatcher is a Session that shares a batch's renders across the
// sessions one publish is delivered to (live.Session.InfoBatchShared): a
// transport that formed a group calls it, and falls back to InfoBatch on a
// Session without it.
type SharedBatcher interface {
	InfoBatchShared(ms []Message, g *live.BroadcastGroup) any
}

func (x native) InfoBatchShared(ms []Message, g *live.BroadcastGroup) any {
	p, err := x.s.InfoBatchShared(deliveries(ms), g)
	return x.infoReply(p, err)
}

func deliveries(ms []Message) []live.Delivery {
	ds := make([]live.Delivery, len(ms))
	for i, m := range ms {
		ds[i] = live.Delivery{Topic: m.Topic, Msg: m.Msg}
	}
	return ds
}

// infoReply is a broadcast reply's message: the error, the patch, or
// nothing.
func (x native) infoReply(p live.Patch, err error) any {
	switch {
	case err != nil:
		return live.ServerMessage{Type: live.Error, Error: x.s.ErrorText(err)}
	case !empty(p):
		return live.PatchMessage(0, p)
	}
	return nil
}

// empty reports whether a patch carries nothing: no update, no tree, no
// error (whatever fields this Vuka's Patch has).
func empty(p live.Patch) bool {
	b, _ := json.Marshal(p)
	return string(b) == "{}"
}
