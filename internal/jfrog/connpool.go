package jfrog

import (
	"slices"
	"strings"
	"sync"
	"time"
)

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
//
// Versions often hold the same big file. Sent by two folders at once it
// would travel twice; one after the other JFrog takes the second one by
// checksum. So a call whose content is on its way waits for that one.
type connPool struct {
	mu       sync.Mutex
	cond     *sync.Cond
	limit    int
	inUse    int
	reserved int // admitted folders that have not taken their first connection
	// admitting is the biggest file of the folder waiting to be let in.
	admitting int64
	waiting   map[*connWait]struct{}
	sending   map[string]int  // content (SHA-1) on its way -> calls carrying it
	sent      map[string]bool // content sent by this task; false = maybe
}

// connCall is one transfer that needs a connection.
type connCall struct {
	size int64
	sha1 []string // contents JFrog may take by checksum
}

func newConnCall(rels []string, manifest map[string]fileCheck) connCall {
	c := connCall{size: callBytes(rels, manifest)}
	for _, rel := range rels {
		if f := manifest[rel]; f.Size >= cliMinChecksumDeploy && f.SHA1 != "" {
			c.sha1 = append(c.sha1, strings.ToLower(f.SHA1))
		}
	}
	return c
}

// connWait is one folder waiting for a connection for any of its calls
// (biggest first).
type connWait struct {
	calls []connCall
	first bool
}

func newConnPool(limit int) *connPool {
	p := &connPool{limit: limit, admitting: -1, waiting: map[*connWait]struct{}{}, sending: map[string]int{}, sent: map[string]bool{}}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// next is the biggest call of w that need not wait for its content to
// arrive with another call, -1 if none.
func (p *connPool) next(w *connWait) int {
	for i, c := range w.calls {
		if c.size < bigFile || !slices.ContainsFunc(c.sha1, func(h string) bool { return p.sending[h] > 0 }) {
			return i
		}
	}
	return -1
}

// biggestWaiting is the size of the biggest call that could start now
// if there were a connection, among the folders' first calls or the
// others; w is left out.
func (p *connPool) biggestWaiting(w *connWait, first bool) int64 {
	most := int64(-1)
	for o := range p.waiting {
		if i := p.next(o); o != w && o.first == first && i >= 0 {
			most = max(most, o.calls[i].size)
		}
	}
	return most
}

// free is how many connections are neither in use nor promised to a
// folder that can use its one now.
func (p *connPool) free() int {
	n := p.limit - p.inUse - p.reserved
	for o := range p.waiting {
		if o.first && p.next(o) < 0 {
			n++
		}
	}
	return n
}

// admit lets the next folder in: once a connection is free that no
// admitted folder has a bigger file for. It promises it to the folder.
func (p *connPool) admit(biggest int64) *connShare {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.admitting = biggest
	for p.free() <= 0 || p.biggestWaiting(nil, false) > biggest {
		p.cond.Wait()
	}
	p.admitting = -1
	p.reserved++
	p.cond.Broadcast()
	return &connShare{pool: p, promised: true}
}

// mayStart returns the call of w to start now, -1 if it has to wait.
func (p *connPool) mayStart(w *connWait) int {
	i := p.next(w)
	if i < 0 {
		return -1
	}
	size := w.calls[i].size
	if w.first && p.limit <= p.inUse || !w.first && (p.free() <= 0 || p.admitting >= size) ||
		p.biggestWaiting(w, w.first) > size {
		return -1
	}
	return i
}

// connShare is one folder's access to the pool. A nil share (folders
// one after another) never waits.
type connShare struct {
	pool     *connPool
	promised bool // guarded by pool.mu
	// The folder's last look at the remote; only its own goroutine
	// uses these.
	remote map[string]remoteEntry
	seenAt time.Time
}

// acquire takes a connection for one of calls and returns which. It
// waits for running transfers to end, so a stop, which ends them, also
// ends the wait; the caller looks at the stop request afterwards. done
// gives the connection back; sent: the whole call went through.
func (s *connShare) acquire(calls ...connCall) (which int, done func(sent bool)) {
	if s == nil {
		return 0, func(bool) {}
	}
	p := s.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	w := &connWait{calls: calls, first: s.promised}
	p.waiting[w] = struct{}{}
	for which = p.mayStart(w); which < 0; which = p.mayStart(w) {
		p.cond.Wait()
	}
	delete(p.waiting, w)
	p.inUse++
	if w.first {
		s.promised = false
		p.reserved--
	}
	for _, h := range calls[which].sha1 {
		p.sending[h]++
	}
	p.cond.Broadcast()
	return which, func(sent bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.inUse--
		for _, h := range calls[which].sha1 {
			p.sending[h]--
			p.sent[h] = p.sent[h] || sent
		}
		p.cond.Broadcast()
	}
}

// already reports whether this task has put content h on JFrog before
// (hit), or may have: another call carries it or failed (maybe).
func (s *connShare) already(h string) (hit, maybe bool) {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	hit, tried := s.pool.sent[h]
	return hit, !hit && (tried || s.pool.sending[h] > 1) // one is the caller's own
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
