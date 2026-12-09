package jfrog

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 0.8.6 (change 3): every task the startup
// reconciliation turns into "interrupted" leaves one platform audit
// row, in the same AuditFunc shape the web layer wires to its audit
// writer (web.New passes Server.auditOp, so the rows are ordinary
// audit records). Terminal tasks and unreadable files produce none,
// and a corrupt file never blocks the start.
func TestOpenReconcileWritesOneAuditRowPerInterruptedTask(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jfrog-tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(tk Task) []byte {
		t.Helper()
		raw, err := json.MarshalIndent(&tk, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, tk.ID+".json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	folder := []FolderResult{{Name: "v1", TargetPrefix: "repo/x/v1"}}
	write(Task{ID: "t-running", StructVersion: TaskStructVersion, State: StateRunning, LayerRel: "P/B/正式版本", Target: "repo/x", User: "alice", Folders: folder})
	write(Task{ID: "t-checking", StructVersion: TaskStructVersion, State: StateChecking, LayerRel: "P/B/正式版本", Target: "repo/x", User: "alice", Folders: folder})
	write(Task{ID: "t-legacy", StructVersion: TaskStructVersion - 1, State: "awaiting_confirm", Target: "repo/y", User: "alice", Folders: folder})
	doneRaw := write(Task{ID: "t-done", StructVersion: TaskStructVersion, State: StateDone, LayerRel: "P/B/正式版本", Target: "repo/x", User: "alice", Folders: folder})
	if err := os.WriteFile(filepath.Join(dir, "t-corrupt.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	type row struct{ user, ip, action, path, result string }
	var rows []row
	m, err := Open(dir, nil, nil, nil, "repo", func(user, ip, action, path, result string) {
		rows = append(rows, row{user, ip, action, path, result})
	})
	if err != nil {
		t.Fatalf("a corrupt task file must not block the start: %v", err)
	}
	defer m.Close()

	// the task state itself is real: in memory and on disk
	for _, id := range []string{"t-running", "t-checking", "t-legacy"} {
		raw, err := os.ReadFile(filepath.Join(dir, id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var back Task
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if back.State != StateInterrupted || back.FinishedAt.IsZero() {
			t.Fatalf("%s on disk: state=%q finished=%v", id, back.State, back.FinishedAt)
		}
		m.mu.Lock()
		mem := m.tasks[id]
		m.mu.Unlock()
		if mem == nil || mem.State != StateInterrupted {
			t.Fatalf("%s in memory: %+v", id, mem)
		}
	}
	// a terminal task is left byte for byte alone
	if after, _ := os.ReadFile(filepath.Join(dir, "t-done.json")); !bytes.Equal(after, doneRaw) {
		t.Fatal("a finished task must not be rewritten by the reconciliation")
	}

	// exactly one reconciliation row per interrupted task, none for the others
	var recon []row
	for _, r := range rows {
		if r.action == "JFrog 启动对账" {
			recon = append(recon, r)
		}
	}
	if len(recon) != 3 {
		t.Fatalf("want 3 reconciliation rows, got %d: %+v", len(recon), rows)
	}
	for _, id := range []string{"t-running", "t-checking", "t-legacy"} {
		n := 0
		for _, r := range recon {
			if strings.Contains(r.result, "任务 "+id+"，") {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("task %s: %d rows, want 1: %+v", id, n, recon)
		}
	}
	for _, r := range recon {
		if r.user != "-" || strings.Contains(r.result, "t-done") || !strings.Contains(r.result, "repo/x/v1") && !strings.Contains(r.result, "repo/y") {
			t.Fatalf("unexpected row: %+v", r)
		}
	}
}
