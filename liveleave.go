package web

import (
	"context"
	"sync"
	"sync/atomic"
)

// liveQueue is how many client messages a connection's reader holds while
// the loop is busy; beyond it the reader waits.
const liveQueue = 64

// msgQueue holds the client messages read and not handled yet. It costs
// nothing while empty: a buffered channel of liveQueue messages would hold
// 2.5 KB for every open page.
type msgQueue struct {
	mu    sync.Mutex
	q     []clientMsg
	ready chan struct{} // signalled when a message is queued
	space chan struct{} // signalled when the loop takes one
}

func newMsgQueue() msgQueue {
	return msgQueue{ready: make(chan struct{}, 1), space: make(chan struct{}, 1)}
}

// len is how many messages wait.
func (m *msgQueue) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.q)
}

// push queues m, waiting while liveQueue are queued already; false when ctx
// ended first.
func (m *msgQueue) push(ctx context.Context, msg clientMsg) bool {
	for {
		m.mu.Lock()
		if len(m.q) < liveQueue {
			m.q = append(m.q, msg)
			m.mu.Unlock()
			select {
			case m.ready <- struct{}{}:
			default:
			}
			return true
		}
		m.mu.Unlock()
		select {
		case <-m.space:
		case <-ctx.Done():
			return false
		}
	}
}

// pop takes the oldest message, and signals again while more are queued.
func (m *msgQueue) pop() (msg clientMsg, ok bool) {
	m.mu.Lock()
	if len(m.q) == 0 {
		m.mu.Unlock()
		return msg, false
	}
	msg, m.q[0] = m.q[0], clientMsg{}
	if m.q = m.q[1:]; len(m.q) == 0 {
		m.q = nil
	}
	more := len(m.q) > 0
	m.mu.Unlock()
	select {
	case m.space <- struct{}{}:
	default:
	}
	if more {
		select {
		case m.ready <- struct{}{}:
		default:
		}
	}
	return msg, true
}

// clientMsg is a client message as the reader passed it on: leaves when it is
// a navigate that leaves the page (conn.leaveEarly).
type clientMsg struct {
	data   []byte
	leaves bool
	req    *eventReq // the HTTP request that carried it (LiveEvents), nil from a socket or a plain stream POST
}

// leaveCtx is a page's context whose renders a navigate leaving the page
// ends without ending the page: end closes the current Done, and renew opens
// a new one before the next handler runs, so each handler sees a context of
// its own that is live. Contexts derived from it keep the Done they were made
// with. It ends for good with its parent.
type leaveCtx struct {
	context.Context
	mu   sync.Mutex
	done chan struct{}
	shut bool // done is closed
	gone bool // the parent ended

	// over is the context of the request an event arrived in (LiveEvents):
	// while it runs, the values it carries — the framework's session and
	// scope, the visitor, the sign-in — answer ahead of the join's.
	over atomic.Pointer[context.Context]
}

func (l *leaveCtx) Value(key any) any {
	if o := l.over.Load(); o != nil {
		if v := (*o).Value(key); v != nil {
			return v
		}
	}
	return l.Context.Value(key)
}

// setOver makes ctx (nil: none) the context whose values answer ahead of
// the page's own.
func (l *leaveCtx) setOver(ctx context.Context) {
	if l == nil {
		return
	}
	if ctx == nil {
		l.over.Store(nil)
		return
	}
	l.over.Store(&ctx)
}

func newLeaveCtx(parent context.Context) *leaveCtx {
	l := &leaveCtx{Context: parent, done: make(chan struct{})}
	context.AfterFunc(parent, func() {
		l.mu.Lock()
		l.gone = true
		l.closeLocked()
		l.mu.Unlock()
	})
	return l
}

func (l *leaveCtx) Done() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.done
}

func (l *leaveCtx) Err() error {
	if err := l.Context.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.shut {
		return context.Canceled
	}
	return nil
}

// end ends what runs with the context now.
func (l *leaveCtx) end() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closeLocked()
	l.mu.Unlock()
}

// renew makes the context live again after end, unless its parent ended.
func (l *leaveCtx) renew() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.shut && !l.gone {
		l.done, l.shut = make(chan struct{}), false
	}
	l.mu.Unlock()
}

func (l *leaveCtx) closeLocked() {
	if !l.shut {
		close(l.done)
		l.shut = true
	}
}
