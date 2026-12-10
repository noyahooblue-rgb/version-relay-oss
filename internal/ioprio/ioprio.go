// Package ioprio runs background work (snapshots, search index, GC,
// recapture, migration) at the operating system's background I/O
// priority (rc5 §15), so a download or an upload the user is waiting
// for wins the disk. Windows: THREAD_MODE_BACKGROUND_BEGIN/END on the
// locked OS thread (low I/O and memory priority). Linux: the idle I/O
// class on the locked thread, restored afterwards. Elsewhere, or when
// the call fails, the work simply runs at normal priority: the
// existing sleep-based yield and the "pause while 20 downloads run"
// rule stay in place as the second layer.
//
// Only the goroutine that calls Background is lowered; goroutines it
// starts run at normal priority. A seal the user clicked must not go
// through here (§15: only pure background work is lowered).
package ioprio

import (
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

var (
	mu      sync.Mutex
	entered = map[string]int64{}
	lowered atomic.Int64
	failed  atomic.Int64
)

// Background runs fn on the current goroutine with its OS thread at
// background I/O priority. kind names the work for Stats.
func Background(kind string, fn func()) {
	mu.Lock()
	entered[kind]++
	mu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	restore, ok := lower()
	if ok {
		lowered.Add(1)
		defer restore()
	} else {
		failed.Add(1)
	}
	fn()
}

// Stats reports how often each kind of work ran through Background,
// and how many runs did (or could not) lower the priority.
type Stats struct {
	Kinds   []string
	Entered map[string]int64
	Lowered int64
	Failed  int64
}

// Snapshot returns the counters (for tests and the diagnostics page).
func Snapshot() Stats {
	mu.Lock()
	defer mu.Unlock()
	st := Stats{Entered: map[string]int64{}, Lowered: lowered.Load(), Failed: failed.Load()}
	for k, v := range entered {
		st.Entered[k] = v
		st.Kinds = append(st.Kinds, k)
	}
	sort.Strings(st.Kinds)
	return st
}
