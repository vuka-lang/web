package web

import (
	"github.com/vuka-lang/web/v2/internal/stophook"
)

func init() {
	stophook.Close = func(app any) {
		a := app.(*App)
		a.hub.closeAll()
		a.parked.closeAll()
		a.partsPark.closeAll()
		a.devSock.close()
	}
	stophook.Force = func(app any) {
		a := app.(*App)
		a.hub.closed.Store(true)
		a.hub.each(func(c *conn) { c.ws.CloseNow() })
		a.devSock.close()
	}
	stophook.Open = func(app any) stophook.Live {
		a := app.(*App)
		var l stophook.Live
		a.hub.each(func(c *conn) {
			if _, ok := c.ws.(*sseConn); ok {
				l.Streams++
			} else {
				l.Sockets++
			}
			if c.pageCtx() != nil {
				l.Joined++
			}
		})
		l.Parked = a.parked.count()
		l.Parts = a.partsPark.count()
		if a.devSock != nil {
			l.Dev = int(a.devSock.conns.Load())
		}
		return l
	}
}

// count is how many pages the store keeps.
func (ps *parkStore[V]) count() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.m)
}
