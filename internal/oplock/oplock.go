// Package oplock is the single lock manager of plan-0.8.0 §6: the
// three lock families (type-layer task locks, version-folder target
// locks, seal/unseal/delete operation registrations) are taken in
// ONE critical section by ONE manager, and no lock is ever held
// while calling the JFrog CLI or doing IO — the no-deadlock premise
// the plan writes down as an implementation constraint.
//
// M1 builds the parts the seal move needs:
//
//   - layer operation registration (seal / unseal / delete /
//     legacy-release / ancestor delete) mutually exclusive with
//     non-terminal tasks under the same type layer (§3: the op
//     registration and the task Start check share this critical
//     section, so the old check-then-act window is closed);
//   - the upload commit gate (§3): an upload landing (temp file →
//     atomic rename) registers as an in-flight commit; the commit
//     point re-checks the freeze state through this manager, and a
//     seal waits until every in-flight commit of the layer has
//     landed or been refused before it starts hashing.
//
// M2 adds the two-level task model's target locks on top of the
// same manager (RegisterTask/UnregisterTask already keep the
// non-terminal task set the op registration consults).
package oplock

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// OpWait is how long an API call or a publish pipeline waits for
// another operation on the same scope. It stays below the 30 s after
// which API clients give up on a request.
const OpWait = 20 * time.Second

// ErrOpBusy is WaitOp's error when the scope is still taken.
var ErrOpBusy = errors.New("该范围有其他操作正在进行")

// LayerOf returns the type layer (first 3 segments) governing a
// slash path, mirroring the 0.8.0 directory model: project / batch /
// type / version-folder / …
func LayerOf(rel string) (string, bool) {
	if rel == "" {
		return "", false
	}
	segs := strings.Split(rel, "/")
	if len(segs) < 3 {
		return "", false
	}
	return strings.Join(segs[:3], "/"), true
}

// IsLayerPath reports whether rel is exactly a type-layer path.
func IsLayerPath(rel string) bool {
	return rel != "" && len(strings.Split(rel, "/")) == 3
}

// underOrEqual reports whether path == prefix or sits below it.
func underOrEqual(prefix, path string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Manager is the shared lock/registration domain. The zero value is
// not usable; build one with New.
type Manager struct {
	mu   sync.Mutex
	cond *sync.Cond

	// freeze reports whether a type layer is currently frozen
	// (sealing / sealed / seal-abnormal). Injected by the wiring
	// layer (it lives in the seal store); nil means never frozen.
	freeze func(layer string) bool

	ops       map[string]string // scope path -> op kind (layer or ancestor scope)
	tasks     map[string]string // task id -> version rel (non-terminal only)
	taskState map[string]string // task id -> last reported state (for refusal messages)
	commits   map[string]int    // layer -> in-flight upload commits
}

// New builds a Manager. freeze may be nil (nothing is ever frozen);
// SetFreeze installs it later — the wiring layer needs the seal
// store and this manager to reference each other, so one direction
// is injected after construction.
func New(freeze func(layer string) bool) *Manager {
	m := &Manager{
		freeze:    freeze,
		ops:       map[string]string{},
		tasks:     map[string]string{},
		taskState: map[string]string{},
		commits:   map[string]int{},
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// SetFreeze installs the freeze predicate after construction.
func (m *Manager) SetFreeze(f func(layer string) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.freeze = f
}

// Frozen reports the layer's freeze state via the injected
// predicate (false when none is installed).
func (m *Manager) Frozen(layer string) bool {
	m.mu.Lock()
	f := m.freeze
	m.mu.Unlock()
	if f == nil {
		return false
	}
	return f(layer)
}

// ---------- layer operations (§3 mutual exclusion) ----------

// BeginOp registers an operation over scope (a type-layer path, or
// an ancestor path for whole-subtree deletes) in the SAME critical
// section that consults the non-terminal task set: it refuses when
// a non-terminal task exists under scope, or when another op covers
// scope (or is covered by it). On success the caller holds the
// returned release func for the WHOLE operation (defer it; for
// async work, defer it inside the goroutine).
func (m *Manager) BeginOp(scope, kind string) (release func(), err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, vrel := range m.tasks {
		if underOrEqual(scope, vrel) {
			state := m.taskState[id]
			if state != "" {
				state = "，状态 " + state
			}
			return nil, fmt.Errorf("该范围存在未结束的 JFrog 上传任务（任务 %s%s），任务结束前不能执行%s", id, state, kind)
		}
	}
	for other := range m.ops {
		if underOrEqual(scope, other) || underOrEqual(other, scope) {
			return nil, fmt.Errorf("该范围已有操作正在进行（%s），请稍后再试", m.ops[other])
		}
	}
	return m.addOpLocked(scope, kind), nil
}

func (m *Manager) addOpLocked(scope, kind string) (release func()) {
	m.ops[scope] = kind
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.ops, scope)
		m.cond.Broadcast()
	}
}

// WaitOp registers an operation like BeginOp, but waits up to limit for
// an operation covering scope to end instead of refusing at once, and
// does not look at JFrog tasks: its callers (API ingest landing, API and
// pipeline seals) never touch what a running task reads. The wait ends
// early when ctx does.
func (m *Manager) WaitOp(ctx context.Context, scope, kind string, limit time.Duration) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer context.AfterFunc(ctx, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.cond.Broadcast()
	})()
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		busy := ""
		for other, k := range m.ops {
			if underOrEqual(scope, other) || underOrEqual(other, scope) {
				busy = k
				break
			}
		}
		if busy == "" {
			return m.addOpLocked(scope, kind), nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w（%s），请稍后再试", ErrOpBusy, busy)
		}
		m.cond.Wait()
	}
}

// OpUnder returns the kind of the operation registered at or above
// path, if any (used by task Start: a task must not start while a
// seal/unseal/delete op covers its version).
func (m *Manager) OpUnder(path string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for scope, kind := range m.ops {
		if underOrEqual(scope, path) {
			return kind, true
		}
	}
	return "", false
}

// HasOp reports whether any operation is registered under scope
// (e.g. a layer delete must refuse while a seal op runs below it).
func (m *Manager) HasOpUnder(scope string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for other := range m.ops {
		if underOrEqual(scope, other) {
			return true
		}
	}
	return false
}

// ---------- non-terminal task set (consulted by BeginOp) ----------

// RegisterTask adds a non-terminal task to the set BeginOp consults.
// Start paths call it inside the same critical section as their
// OpUnder check (see Manager.CheckTaskStart).
func (m *Manager) RegisterTask(id, versionRel string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tasks[id] = versionRel
}

// SetTaskState records a task's current state so refusal messages
// can name it (e.g. awaiting_confirm tells the operator exactly why
// the layer is protected).
func (m *Manager) SetTaskState(id, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[id]; ok {
		m.taskState[id] = state
	}
}

// UnregisterTask drops a task that reached a terminal state.
func (m *Manager) UnregisterTask(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tasks, id)
	delete(m.taskState, id)
}

// CheckTaskStart atomically refuses a task start when an operation
// covers the version (the Start side of the §3 same-critical-section
// rule) and registers the task when it may start.
func (m *Manager) CheckTaskStart(id, versionRel string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for scope, kind := range m.ops {
		if underOrEqual(scope, versionRel) {
			return fmt.Errorf("该版本所在范围正在执行%s，操作结束前不能发起上传任务", kind)
		}
	}
	m.tasks[id] = versionRel
	return nil
}

// ActiveTaskUnder returns a non-terminal task id under scope, if
// any (read-only query for guards that only need the fact).
func (m *Manager) ActiveTaskUnder(scope string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, vrel := range m.tasks {
		if underOrEqual(scope, vrel) {
			return id, true
		}
	}
	return "", false
}

// ---------- upload commit gate (§3) ----------

// BeginCommit is the upload landing's commit point: it re-checks
// the freeze state of the governing type layer in this manager's
// critical section. A frozen layer refuses the commit (the caller
// drops the temp file — a half file must never enter a manifest);
// otherwise the commit is registered as in-flight so a seal that
// starts afterwards waits for it (WaitCommitsDrained) instead of
// racing the rename. Paths above the type layer have no governing
// layer and always commit.
func (m *Manager) BeginCommit(dirRel string) (release func(), frozen bool) {
	layer, ok := LayerOf(dirRel)
	if !ok {
		return func() {}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.freeze != nil && m.freeze(layer) {
		return nil, true
	}
	m.commits[layer]++
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.commits[layer]--
		if m.commits[layer] <= 0 {
			delete(m.commits, layer)
		}
		m.cond.Broadcast()
	}, false
}

// WaitCommitsDrained blocks until no upload commit is in flight for
// the layer. Seal calls it AFTER the layer entered the sealing
// state (so no new commit can register — BeginCommit refuses frozen
// layers) and BEFORE hashing: the seal then provably covers only
// fully landed files.
func (m *Manager) WaitCommitsDrained(layer string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.commits[layer] > 0 {
		m.cond.Wait()
	}
}

// InFlightCommits reports the layer's in-flight commit count
// (tests and diagnostics).
func (m *Manager) InFlightCommits(layer string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.commits[layer]
}
