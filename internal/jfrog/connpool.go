package jfrog

import "sync"

// DefaultConnections is how many files one task sends to JFrog at the
// same time when jfrog.upload_connections is not set. MaxConnections
// is the most that setting accepts.
const (
	DefaultConnections = SpecThreads
	MaxConnections     = 8
)

// connections is the number of files a task may send at once.
func (m *Manager) connections() int {
	if m.Connections <= 0 {
		return DefaultConnections
	}
	return min(m.Connections, MaxConnections)
}

// connPool shares a task's connections between its version folders.
//
// One file travels over one connection, so a task is fastest when the
// biggest files start first and no connection waits while files are
// left. Every admitted folder is promised one connection, so its
// biggest file starts right after its own look at the remote; what is
// left over goes to the biggest file still waiting.
type connPool struct {
	mu       sync.Mutex
	cond     *sync.Cond
	limit    int
	inUse    int
	reserved int // admitted folders that have not taken their first connection
	waiting  map[*connWait]struct{}
}

type connWait struct {
	size  int64
	first bool
}

func newConnPool(limit int) *connPool {
	p := &connPool{limit: limit, waiting: map[*connWait]struct{}{}}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// admit waits until a connection is free that no admitted folder wants,
// then promises it to the returned folder share.
func (p *connPool) admit() *connShare {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.limit-p.inUse-p.reserved <= 0 || len(p.waiting) > 0 {
		p.cond.Wait()
	}
	p.reserved++
	return &connShare{pool: p, promised: true}
}

// mayStart reports whether w is the one to serve next.
func (p *connPool) mayStart(w *connWait) bool {
	free := p.limit - p.inUse
	if !w.first {
		free -= p.reserved
	}
	if free <= 0 {
		return false
	}
	for o := range p.waiting {
		if o != w && o.first == w.first && o.size > w.size {
			return false
		}
	}
	return true
}

// connShare is one folder's access to the pool. A nil share (folders
// one after another) never waits.
type connShare struct {
	pool     *connPool
	promised bool // guarded by pool.mu
}

// acquire takes one connection for a transfer of size bytes. It waits
// for running transfers to end, so a stop, which ends them, also ends
// the wait; the caller looks at the stop request afterwards.
func (s *connShare) acquire(size int64) {
	if s == nil {
		return
	}
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	w := &connWait{size: size, first: s.promised}
	p.waiting[w] = struct{}{}
	for !p.mayStart(w) {
		p.cond.Wait()
	}
	delete(p.waiting, w)
	p.inUse++
	if w.first {
		s.promised = false
		p.reserved--
	}
	p.cond.Broadcast()
}

func (s *connShare) release() {
	if s == nil {
		return
	}
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	s.pool.inUse--
	s.pool.cond.Broadcast()
}

// close gives back the promised connection of a folder that turned out
// to have nothing to send.
func (s *connShare) close() {
	if s == nil {
		return
	}
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	if s.promised {
		s.promised = false
		s.pool.reserved--
		s.pool.cond.Broadcast()
	}
}
