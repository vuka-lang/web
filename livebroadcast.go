package web

import (
	"sync/atomic"
	"time"

	"github.com/vuka-lang/ui/v2/live"
)

// sharedBatch is one published message's live.BroadcastGroup and the count
// of connections still to take it: the group closes once every delivery
// was processed, or after shareFor as a backstop for a connection that
// never drains (its loop held by a long handler, or it is leaving). A
// closed group only means a private render, never an error
// (vuka-lang/ui#137).
type sharedBatch struct {
	g *live.BroadcastGroup
	n atomic.Int32
	t *time.Timer
}

// shareFor bounds how long a group holds its trees for connections that
// haven't drained their inbox yet.
const shareFor = 10 * time.Second

func newSharedBatch(n int) *sharedBatch {
	b := &sharedBatch{g: live.NewBroadcastGroup()}
	b.n.Store(int32(n))
	b.t = time.AfterFunc(shareFor, b.g.Close)
	return b
}

// done notes one delivery taken; the last one closes the group.
func (b *sharedBatch) done() {
	if b == nil {
		return
	}
	if b.n.Add(-1) == 0 {
		b.t.Stop()
		b.g.Close()
	}
}
