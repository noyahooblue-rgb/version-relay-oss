package pkgview

// Who gets to unpack next.
//
// Two lanes, so that one big package never holds up small ones:
//
//   - laneNormal (2 at a time): index builds and reading single files.
//   - laneBig (1 at a time): only unpacking one nested archive above 64 MB
//     (or one file that big out of an archive) into a temp file. Work
//     waiting for this lane holds no normal slot.
//
// Within a lane the person served longest ago goes first, so clicking
// many times does not get anyone ahead of the others, and one person
// never holds more than one slot of a lane, so nobody can fill it alone.
// Background work
// (indexes after sealing) runs only when nobody else is waiting and takes
// at most one normal slot.

import (
	"context"
	"sync"
	"time"
)

const (
	laneNormal = iota
	laneBig
	laneCount
)

const (
	normalSlots = 2
	bigSlots    = 1
	// maxWaitingPerKey bounds how many requests of one person may queue.
	maxWaitingPerKey = 8
	// maxRemembered bounds the "last served" memory.
	maxRemembered = 4096
)

// ticket is one piece of work moving through the lanes. Its fields are
// guarded by queue.mu.
type ticket struct {
	key     string
	bg      bool
	holding [laneCount]int
}

type waiter struct {
	t        *ticket
	seq      uint64
	wait     time.Duration
	ready    chan struct{} // closed when the slot is granted
	promoted chan struct{} // closed when background work becomes foreground
}

type lane struct {
	slots     int
	running   int
	runningBG int
	byKey     map[string]int // foreground slots held, by person
	waiting   []*waiter
	last      map[string]uint64
}

type queue struct {
	mu      sync.Mutex
	seq     uint64
	lanes   [laneCount]lane
	waiting map[string]int // foreground requests queued, by person
}

func newQueue() *queue {
	q := &queue{waiting: map[string]int{}}
	q.lanes[laneNormal] = lane{slots: normalSlots, byKey: map[string]int{}, last: map[string]uint64{}}
	q.lanes[laneBig] = lane{slots: bigSlots, byKey: map[string]int{}, last: map[string]uint64{}}
	return q
}

func (l *lane) admits(t *ticket) bool {
	if l.running >= l.slots {
		return false
	}
	if t.bg {
		return l.runningBG == 0
	}
	return l.byKey[t.key] == 0
}

func (l *lane) count(key string, n int) {
	if l.byKey[key] += n; l.byKey[key] == 0 {
		delete(l.byKey, key)
	}
}

// grantLocked hands free slots to the waiters whose turn it is.
func (q *queue) grantLocked(l *lane, which int) {
	for {
		best := -1
		for i, w := range l.waiting {
			if !l.admits(w.t) {
				continue
			}
			if best < 0 || l.before(w, l.waiting[best]) {
				best = i
			}
		}
		if best < 0 {
			return
		}
		w := l.waiting[best]
		l.waiting = append(l.waiting[:best], l.waiting[best+1:]...)
		q.leaveLocked(w.t)
		q.takeLocked(l, which, w.t)
		close(w.ready)
	}
}

func (l *lane) before(a, b *waiter) bool {
	if a.t.bg != b.t.bg {
		return !a.t.bg
	}
	if la, lb := l.last[a.t.key], l.last[b.t.key]; la != lb {
		return la < lb
	}
	return a.seq < b.seq
}

func (q *queue) takeLocked(l *lane, which int, t *ticket) {
	l.running++
	if t.bg {
		l.runningBG++
	} else {
		l.count(t.key, 1)
	}
	t.holding[which]++
	q.seq++
	if len(l.last) >= maxRemembered {
		l.last = map[string]uint64{}
	}
	l.last[t.key] = q.seq
}

func (q *queue) leaveLocked(t *ticket) {
	if t.bg {
		return
	}
	if q.waiting[t.key]--; q.waiting[t.key] <= 0 {
		delete(q.waiting, t.key)
	}
}

// acquire waits for a slot. wait bounds the queueing time of foreground
// work; background work waits until ctx ends. queued reports whether it
// had to wait at all.
func (q *queue) acquire(ctx context.Context, which int, t *ticket, wait time.Duration, onQueued func()) (release func(), queued bool, err error) {
	if err := context.Cause(ctx); err != nil {
		return nil, false, err
	}
	l := &q.lanes[which]
	q.mu.Lock()
	if len(l.waiting) == 0 && l.admits(t) {
		q.takeLocked(l, which, t)
		q.mu.Unlock()
		return q.releaser(which, t), false, nil
	}
	if !t.bg {
		if q.waiting[t.key] >= maxWaitingPerKey {
			q.mu.Unlock()
			return nil, false, ErrTooManyWaiting
		}
		q.waiting[t.key]++
	}
	q.seq++
	w := &waiter{t: t, seq: q.seq, wait: wait, ready: make(chan struct{}), promoted: make(chan struct{})}
	bg := t.bg
	l.waiting = append(l.waiting, w)
	// The newcomer may be allowed in where those already waiting are not
	// (a background build waits for the other background build).
	q.grantLocked(l, which)
	q.mu.Unlock()

	select {
	case <-w.ready:
		return q.releaser(which, t), false, nil
	default:
	}
	if onQueued != nil {
		onQueued()
	}
	var timeout <-chan time.Time
	promoted := w.promoted
	if !bg {
		tm := time.NewTimer(wait)
		defer tm.Stop()
		timeout, promoted = tm.C, nil
	}
	for {
		select {
		case <-w.ready:
			return q.releaser(which, t), true, nil
		case <-promoted:
			tm := time.NewTimer(wait)
			defer tm.Stop()
			timeout, promoted = tm.C, nil
			continue
		case <-timeout:
			err = ErrQueueTimeout
		case <-ctx.Done():
			err = context.Cause(ctx)
		}
		break
	}
	q.mu.Lock()
	for i, o := range l.waiting {
		if o == w {
			l.waiting = append(l.waiting[:i], l.waiting[i+1:]...)
			q.leaveLocked(t)
			q.mu.Unlock()
			return nil, true, err
		}
	}
	q.mu.Unlock()
	// Granted at the same moment: give it back unless it still helps.
	rel := q.releaser(which, t)
	if ctx.Err() == nil {
		return rel, true, nil
	}
	rel()
	return nil, true, err
}

func (q *queue) releaser(which int, t *ticket) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			q.mu.Lock()
			defer q.mu.Unlock()
			l := &q.lanes[which]
			l.running--
			if t.bg {
				l.runningBG--
			} else {
				l.count(t.key, -1)
			}
			t.holding[which]--
			q.grantLocked(l, which)
		})
	}
}

// promote turns background work into foreground work for key: someone is
// now waiting for its result.
func (q *queue) promote(t *ticket, key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !t.bg {
		return
	}
	t.bg = false
	t.key = key
	for i := range q.lanes {
		l := &q.lanes[i]
		l.runningBG -= t.holding[i]
		if t.holding[i] > 0 {
			l.count(key, t.holding[i])
		}
		for _, w := range l.waiting {
			if w.t == t {
				q.waiting[key]++
				close(w.promoted)
			}
		}
		q.grantLocked(l, i)
	}
}

// shouldGiveWay reports whether a normal slot that t holds would let in
// somebody who is waiting. That includes the same person: with one slot
// each, a click on a small package must not wait for the whole index of
// the big one opened before it.
func (q *queue) shouldGiveWay(t *ticket) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	l := &q.lanes[laneNormal]
	for _, w := range l.waiting {
		if w.t.bg {
			continue
		}
		held := l.byKey[w.t.key]
		if !t.bg && w.t.key == t.key {
			held -= t.holding[laneNormal]
		}
		if held == 0 {
			return true
		}
	}
	return false
}

// flight lets several requests for the same thing share one run. The
// first one works, the others wait; when it gives up (its browser left,
// it waited too long) one of the others takes over.
type flight struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	t    *ticket
	done chan struct{}
	val  any
	err  error
}

// do returns the shared result. retry decides whether a waiting request
// should start over after the working one failed with err.
func (f *flight) do(ctx context.Context, q *queue, key string, t *ticket, retry func(error) bool, work func() (any, error)) (any, error) {
	for {
		f.mu.Lock()
		c, busy := f.calls[key]
		if !busy {
			c = &flightCall{t: t, done: make(chan struct{})}
			f.calls[key] = c
		}
		f.mu.Unlock()
		if !busy {
			c.err = errAborted // a panic in work must not strand the others
			func() {
				defer func() {
					f.mu.Lock()
					delete(f.calls, key)
					f.mu.Unlock()
					close(c.done)
				}()
				c.val, c.err = work()
			}()
			return c.val, c.err
		}
		q.mu.Lock()
		bg, k := t.bg, t.key
		q.mu.Unlock()
		if !bg {
			q.promote(c.t, k)
		}
		select {
		case <-c.done:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		if c.err == nil || !retry(c.err) {
			return c.val, c.err
		}
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
	}
}
