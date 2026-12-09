package upload

// 0.8.2 Q3: ListUnfinished — the "my unfinished uploads" list
// behind POST /api/upload/unfinished.

import (
	"testing"
	"time"
)

func TestQ3V082ListUnfinished(t *testing.T) {
	now := time.Now()
	ttl := 24 * time.Hour
	m := &Manager{sessions: map[string]*session{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": {meta: Meta{
			ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Username: "alice",
			TargetRel: "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0/a.bin",
			State:     "active", LastActive: now.Add(-time.Hour),
		}},
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": {meta: Meta{
			ID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Username: "alice",
			TargetRel: "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0/b.bin",
			State:     "active", LastActive: now.Add(-10 * time.Minute),
		}},
		"cccccccccccccccccccccccccccccccc": {meta: Meta{
			ID: "cccccccccccccccccccccccccccccccc", Username: "alice",
			TargetRel: "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0/c.bin",
			State:     "active", LastActive: now.Add(-25 * time.Hour), // stale: past TTL
		}},
		"dddddddddddddddddddddddddddddddd": {meta: Meta{
			ID: "dddddddddddddddddddddddddddddddd", Username: "alice",
			TargetRel: "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0/d.bin",
			State:     "hash_mismatch", LastActive: now.Add(-time.Minute), // kept for investigation, not resumable
		}},
		"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee": {meta: Meta{
			ID: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", Username: "bob",
			TargetRel: "DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0/e.bin",
			State:     "active", LastActive: now.Add(-time.Minute), // another user
		}},
	}}

	got := m.ListUnfinished("alice", now, ttl)
	if len(got) != 2 {
		t.Fatalf("alice unfinished = %d, want 2 (active + recent only)", len(got))
	}
	// Newest first.
	if got[0].ID != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" || got[1].ID != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("order = %v, want newest-first", []string{got[0].ID, got[1].ID})
	}
	if got := m.ListUnfinished("bob", now, ttl); len(got) != 1 {
		t.Fatalf("bob unfinished = %d, want 1", len(got))
	}
	if got := m.ListUnfinished("carol", now, ttl); len(got) != 0 {
		t.Fatalf("carol unfinished = %d, want 0", len(got))
	}
}
