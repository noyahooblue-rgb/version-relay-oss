package web

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/config"
)

func TestN9_03_StartupCleansOrphanTmpAndAudits(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()

	// Pre-seed matching orphan .tmp files across data_dir, seals/, and jfrog-tasks/.
	sidecarTmp := filepath.Join(dataDir, "seals", strings.Repeat("a", 64)+".checks.json.tmp")
	sealRecTmp := filepath.Join(dataDir, "seals", strings.Repeat("b", 64)+".json.tmp")
	rootStateTmp := filepath.Join(dataDir, "space.json.tmp")
	taskTmp := filepath.Join(dataDir, "jfrog-tasks", strings.Repeat("c", 32)+".json.tmp")

	// Pre-seed non-matching .tmp files that MUST NOT be touched.
	keepRootCustom := filepath.Join(dataDir, "custom-notes.tmp")
	keepSealShort := filepath.Join(dataDir, "seals", "short.checks.json.tmp")
	keepSealOther := filepath.Join(dataDir, "seals", "manual.tmp")
	keepTaskBad := filepath.Join(dataDir, "jfrog-tasks", "not-a-task-id.json.tmp")
	keepInStorageRoot := filepath.Join(root, "users.json.tmp")

	mustRemove := []string{sidecarTmp, sealRecTmp, rootStateTmp, taskTmp}
	mustKeep := []string{keepRootCustom, keepSealShort, keepSealOther, keepTaskBad, keepInStorageRoot}

	for _, p := range append(append([]string(nil), mustRemove...), mustKeep...) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("orphan"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
`, root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test-n9-03")
	if err != nil {
		t.Fatalf("New server: %v", err)
	}
	defer srv.Close()

	// 1. All matching orphan .tmp files must be removed.
	for _, p := range mustRemove {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("expected orphan tmp %s to be removed at startup, stat err = %v", p, err)
		}
	}

	// 2. Non-matching files and files outside data_dir must remain untouched.
	for _, p := range mustKeep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("expected non-matching file %s to remain untouched, stat err = %v", p, err)
		}
	}

	// 3. Each removed orphan .tmp must have its own audit log entry.
	logsDir := filepath.Join(dataDir, "logs")
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		t.Fatalf("read logs dir: %v", err)
	}
	var auditText strings.Builder
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "audit-") && strings.HasSuffix(e.Name(), ".log") {
			b, err := os.ReadFile(filepath.Join(logsDir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			auditText.Write(b)
		}
	}
	logBody := auditText.String()
	wantAuditTargets := []string{
		"seals/" + strings.Repeat("a", 64) + ".checks.json.tmp",
		"seals/" + strings.Repeat("b", 64) + ".json.tmp",
		"space.json.tmp",
		"jfrog-tasks/" + strings.Repeat("c", 32) + ".json.tmp",
	}
	for _, target := range wantAuditTargets {
		if !strings.Contains(logBody, target) {
			t.Errorf("expected audit log to record cleanup of %q; audit log:\n%s", target, logBody)
		}
	}
	if cnt := strings.Count(logBody, "启动清理孤儿临时文件"); cnt != len(wantAuditTargets) {
		t.Errorf("expected %d startup tmp cleanup audit lines, got %d; audit log:\n%s", len(wantAuditTargets), cnt, logBody)
	}
}
