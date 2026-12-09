// Shared-lock-manager wiring (plan-0.8.0 §3/§6).
//
// The jfrog Manager keeps its own fine-grained locks for the 0.7.0
// task pipeline; M1 additionally mirrors the non-terminal task set
// into the shared oplock.Manager so that type-layer operations
// (seal / unseal / delete / legacy release) and task starts consult
// ONE critical section at the layer scope. Registration points:
// Open (surviving tasks), StartEx (creation), finish (terminal).
// M2's two-level task model registers through the same hooks.
package jfrog

import "version-relay/internal/oplock"

// SetOps installs the shared lock manager (wiring layer) and
// mirrors the currently non-terminal tasks into it (Open ran before
// the wiring existed). Nil-safe: without it the manager behaves
// exactly as in 0.7.0.
func (m *Manager) SetOps(ops *oplock.Manager) {
	m.ops = ops
	if ops == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, vrel := range m.active {
		ops.RegisterTask(id, vrel)
		if t := m.tasks[id]; t != nil {
			ops.SetTaskState(id, t.State)
		}
	}
}

// mirrorTaskState pushes a task's current state into the shared
// manager so layer-operation refusals can name it (T27: the refusal
// must say awaiting_confirm, not just "a task exists").
func (m *Manager) mirrorTaskState(id string) {
	if m.ops == nil {
		return
	}
	if t, ok := m.Get(id); ok {
		m.ops.SetTaskState(id, t.State)
	}
}

// BeginLayerOp registers a type-layer operation (seal / unseal /
// delete / legacy release) in the shared lock domain: it refuses
// while a non-terminal task exists under the layer, or another op
// covers the scope. The caller holds the release for the whole
// operation. Without a shared manager it degrades to a per-version
// no-op success — the web layer only calls it when wired.
func (m *Manager) BeginLayerOp(scope, kind string) (func(), error) {
	if m.ops == nil {
		return func() {}, nil
	}
	return m.ops.BeginOp(scope, kind)
}

// ActiveTaskUnderLayer returns a non-terminal task under a layer
// scope from the manager's own registry (read-only guard input).
func (m *Manager) ActiveTaskUnderLayer(scope string) (*Task, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, vrel := range m.active {
		if vrel == scope || (len(vrel) > len(scope) && vrel[:len(scope)+1] == scope+"/") {
			cp := *m.tasks[id]
			return &cp, true
		}
	}
	return nil, false
}
