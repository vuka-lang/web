package web

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2/live"
	"github.com/vuka-lang/web/v2/internal/liveproto"
)

// LiveHibernateAfter puts a joined page that sends and receives nothing for d
// to sleep: the session, with its components, is written down as a few bytes
// (about two for each component) and let go, and the page keeps its socket,
// its subscriptions and the trees its browser shows. Its next event,
// broadcast or navigation makes the session again, the way a reconnect
// adopts a parked one, before it is handled: a broadcast to a sleeping page
// reaches its components' Update methods and is rendered as it is for a
// page that never slept, and the page answers as it did. Off by default (0).
//
// A component keeps its page awake when what it holds can't be read back as
// it was: a pointer, interface, func or channel that is set, memory shared
// with another field, a deferred group, a form, a stream, a Call, an Unmount
// hook (its mount would never be undone), a field kept in the address. Such
// a page stays as it is, and is tried again after its next activity;
// LiveSleeping counts the pages asleep. Pages whose components keep plain
// data in their fields, the usual kind, and host components (embed, Python)
// whose state is JSON, sleep. A render must be a function of the
// component's state and props, as it must for reused renders; a page that
// renders another markup after sleeping than the browser shows is sent the
// difference with its next reply, and fails a verifying run (VUKA_LIVE_VERIFY).
//
// Set it below LiveIdleTimeout, which ends a page asleep as one awake.
func LiveHibernateAfter(d time.Duration) Option {
	return OptionFunc(func(a *App) { a.hub.hibernateAfter = d })
}

// LiveSleeping is how many of the app's live pages are asleep now.
func (a *App) LiveSleeping() int { return int(a.hub.sleeping.Load()) }

// sleepStats counts what hibernation did, for the dashboards and the load test.
type sleepStats struct {
	slept, woke, refused, failed atomic.Uint64
	bytes                        atomic.Int64 // what the pages asleep now hold
}

// LiveSleepBytes is what the pages asleep now hold of their sessions: the
// bytes their components' states and the browsers' statics take, apart from
// the trees the browsers show, which are stored once for all pages.
func (a *App) LiveSleepBytes() int64 { return a.hub.sleepN.bytes.Load() }

// LiveSleepStats is how many pages fell asleep, woke, stayed awake because
// they couldn't be written down, and failed to wake (their browsers load the
// page again), since the app started.
func (a *App) LiveSleepStats() (slept, woke, refused, failed uint64) {
	s := &a.hub.sleepN
	return s.slept.Load(), s.woke.Load(), s.refused.Load(), s.failed.Load()
}

// sleeping is the session of a page asleep: it answers what doesn't need the
// page, and the connection wakes it before anything else.
type sleeping struct {
	z    *liveproto.Sleeper
	size int
}

var errAsleep = errors.New("web: a page asleep was used before it woke")

func (s *sleeping) Join(int) any                      { panic(errAsleep) }
func (s *sleeping) Event(live.ClientMessage) any      { panic(errAsleep) }
func (s *sleeping) InfoBatch([]liveproto.Message) any { panic(errAsleep) }
func (s *sleeping) Topics() []string                  { return s.z.Topics() }
func (s *sleeping) Close()                            { s.z.Release() }
func (s *sleeping) Navigate(int, string, live.Route, bool) (any, bool) {
	panic(errAsleep)
}

// sleepNow puts the page to sleep when it can be and has nothing under way;
// when it can't, it is left awake until it does something.
func (l *loop) sleepNow() {
	c := l.c
	if c.s == nil || c.asleep() || c.ev != nil || c.answering {
		return
	}
	c.mu.Lock()
	busy := len(c.inbox) > 0
	c.mu.Unlock()
	if busy || c.in.len() > 0 || c.out.busy() {
		l.hib.Reset(l.a.hub.hibernateAfter) // something is on its way: look again later
		return
	}
	z, err := liveproto.Sleep(c.s)
	if err != nil {
		c.app.hub.sleepN.refused.Add(1)
		c.noteSleep("stays awake", err.Error())
		return
	}
	c.clearAhead()
	c.endLoads()
	c.s = &sleeping{z, z.Size()}
	c.app.hub.sleeping.Add(1)
	c.app.hub.sleepN.bytes.Add(int64(z.Size()))
	c.app.hub.sleepN.slept.Add(1)
	c.syncTopics() // a page prefetched ahead of is no longer
	c.noteSleep("fell asleep", "its session is written down in "+strconv.Itoa(z.Size())+" bytes")
}

// asleep reports whether the page's session is written down.
func (c *conn) asleep() bool {
	_, ok := c.s.(*sleeping)
	return ok
}

// wakeUp makes the session of a page asleep again, before the message,
// broadcast or navigation that came for it is handled; false when it can't be,
// and the page must load again.
func (c *conn) wakeUp() bool {
	z, ok := c.s.(*sleeping)
	if !ok {
		return true
	}
	s, err := z.z.Wake()
	if err != nil {
		c.app.hub.sleepN.failed.Add(1)
		c.app.hub.sleeping.Add(-1)
		c.app.hub.sleepN.bytes.Add(-int64(z.size))
		c.s = nil // what Wake couldn't make is given up, and the page ends
		c.noteSleep("failed to wake", err.Error())
		return false
	}
	c.s = s
	c.app.hub.sleeping.Add(-1)
	c.app.hub.sleepN.bytes.Add(-int64(z.size))
	c.app.hub.sleepN.woke.Add(1)
	if e, ok := s.(interface {
		SetShared(*live.SharedSet, live.SharedLinks)
	}); ok {
		e.SetShared(c.app.shared, c)
	}
	if e, ok := s.(interface{ SetErrorText(func(error) string) }); ok {
		e.SetErrorText(c.errorText)
	}
	c.noteSleep("woke", "")
	return true
}

// wakeInGate wakes the page for the broadcasts waiting for it under the
// permit a broadcast's render takes, so that a broadcast to many sleeping
// pages wakes them as it renders them, a few at a time.
func (c *conn) wakeInGate(ctx context.Context) bool {
	if !c.asleep() {
		return true
	}
	release := broadcastGate.acquire(ctx)
	if release == nil {
		return false
	}
	defer release()
	return c.wakeUp()
}

// endSleep gives up a page that ends asleep.
func (c *conn) endSleep() {
	if z, ok := c.s.(*sleeping); ok {
		c.app.hub.sleeping.Add(-1)
		c.app.hub.sleepN.bytes.Add(-int64(z.size))
	}
}
