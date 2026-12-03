package hostproto

// PoolStats is a pool's load now, for the engine's metrics: read on a
// scrape, never on a call's path.
type PoolStats struct {
	Target   int   // the connections the pool is to hold
	Limit    int   // the calls each may have in flight once scheduled; 0: no limit
	InFlight []int // each connection's calls in flight, in the pool's order
	Waiting  int   // calls waiting for a connection: every one full, or none connected
	Queued   int   // calls waiting behind their session's call in flight
}

// Stats is the pool's load now.
func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := PoolStats{Target: p.target, Limit: p.limit, InFlight: make([]int, len(p.members)), Waiting: len(p.waiters)}
	for i, m := range p.members {
		s.InFlight[i] = m.inflight
	}
	for _, ss := range p.sessions {
		s.Queued += len(ss.waiters)
	}
	return s
}
