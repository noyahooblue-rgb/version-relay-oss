package main

// Stage 1d CLI tests (plan-0.7.0 §8): the jfrog-target subcommand
// half of T10 (CLI writes are the same settings file the web layer
// reads; CLI changes land in the same audit log, §3.4 primary plan)
// and T29's real-two-process concurrency check.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/audit"
	"version-relay/internal/jfrog"
)

// writeTargetCfg writes a minimal config pointing at fresh temp
// root/data dirs and returns (cfgPath, dataDir).
func writeTargetCfg(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	cfgYAML := fmt.Sprintf(`
server:
  listen: ":0"
storage:
  root: %q
  data_dir: %q
jfrog:
  repo_name: "vr-test-repo"
`, root, dataDir)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath, dataDir
}

func TestJFrogTargetCLISetShowClear(t *testing.T) {
	cfgPath, dataDir := writeTargetCfg(t)

	// show on a fresh data dir: factory default synthesized.
	if code := run([]string{"jfrog-target", "show", "-config", cfgPath}); code != 0 {
		t.Fatalf("show (factory) exit = %d", code)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "jfrog-targets.json")); !os.IsNotExist(err) {
		t.Fatal("show must not create the settings file (factory view is synthesized)")
	}

	// set two items; the third stays untouched.
	if code := run([]string{"jfrog-target", "set", "-config", cfgPath,
		"-default", "vr-test-repo/{批次}/", "-formal", "vr-test-repo/formal/"}); code != 0 {
		t.Fatalf("set exit = %d", code)
	}
	store := jfrog.NewTargetStore(dataDir, "vr-test-repo")
	cur, err := store.Get()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Default != "vr-test-repo/{批次}/" || cur.FormalOverride != "vr-test-repo/formal/" ||
		cur.FuncOverride != "" || cur.Revision != 1 || cur.UpdatedVia != "cli" ||
		!strings.HasPrefix(cur.UpdatedBy, "cli:") {
		t.Fatalf("settings after CLI set = %+v", cur)
	}

	// Invalid template is refused by the same ValidateTemplate.
	if code := run([]string{"jfrog-target", "set", "-config", cfgPath,
		"-default", "vr-test-repo/{版本号}/"}); code == 0 {
		t.Fatal("set with {版本号} should fail")
	}
	cur2, _ := store.Get()
	if cur2.Revision != 1 {
		t.Fatalf("revision moved after refused set: %+v", cur2)
	}

	// clear formal → back to default; clear again is a no-op success.
	if code := run([]string{"jfrog-target", "clear", "formal", "-config", cfgPath}); code != 0 {
		t.Fatalf("clear formal exit = %d", code)
	}
	cur3, _ := store.Get()
	if cur3.FormalOverride != "" || cur3.Revision != 2 {
		t.Fatalf("after clear = %+v", cur3)
	}
	if code := run([]string{"jfrog-target", "clear", "-config", cfgPath, "formal"}); code != 0 {
		t.Fatalf("clear (already empty) exit = %d", code)
	}
	if code := run([]string{"jfrog-target", "clear", "bogus", "-config", cfgPath}); code == 0 {
		t.Fatal("clear with a bogus kind should fail")
	}

	// §3.4 primary plan: both CLI changes appended audit lines to
	// the service's daily log, byte-format-aligned with DailyWriter
	// output (RFC3339 prefix + "cli:<user> - JFrog 目标路径设置 - …").
	auditPath := filepath.Join(dataDir, "logs", "audit-"+time.Now().Format("2006-01-02")+".log")
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "JFrog 目标路径设置") {
			hits = append(hits, line)
		}
	}
	if len(hits) != 2 {
		t.Fatalf("CLI audit lines = %d, want 2 (set + clear): %v", len(hits), hits)
	}
	// S8-1 (0.8.2): CLI audit lines are
	// JSON records now — assert the record's fields instead of
	// the pre-0.8.2 text shape.
	for _, line := range hits {
		var rec audit.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("CLI audit line is not a JSON record: %q (%v)", line, err)
		}
		if !strings.HasPrefix(rec.Login, "cli:") || rec.Action != "JFrog 目标路径设置" || rec.Object != "-" || rec.Time == "" {
			t.Fatalf("CLI audit record mismatch: %q", line)
		}
	}
	if !strings.Contains(hits[0], "默认路径: vr-test-repo/ → vr-test-repo/{批次}/") ||
		!strings.Contains(hits[0], "正式版本单独设置: （空） → vr-test-repo/formal/") {
		t.Fatalf("set audit line = %q", hits[0])
	}
	if !strings.Contains(hits[1], "正式版本单独设置: vr-test-repo/formal/ → （空）") {
		t.Fatalf("clear audit line = %q", hits[1])
	}
}

// T29 (process level): two real CLI processes race to set different
// defaults. The cross-process lock + revision check must guarantee
// no lost update: the final file holds ONE writer's complete value,
// its revision equals the number of successful writes, and any
// losing process either succeeded serially or reported the
// revision conflict (never a silent overwrite).
func TestT29TwoCLIProcessesConcurrentSet(t *testing.T) {
	cfgPath, dataDir := writeTargetCfg(t)
	exe := filepath.Join(t.TempDir(), "version-relay")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-o", exe, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, out)
	}

	defaults := []string{"vr-test-repo/proc-a/", "vr-test-repo/proc-b/"}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	outputs := make([]string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(exe, "jfrog-target", "set", "-config", cfgPath, "-default", defaults[i])
			out, err := cmd.CombinedOutput()
			outputs[i] = string(out)
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					codes[i] = ee.ExitCode()
					return
				}
				codes[i] = -1
				return
			}
			codes[i] = 0
		}(i)
	}
	wg.Wait()

	successes := 0
	for i, code := range codes {
		if code == 0 {
			successes++
		} else if !strings.Contains(outputs[i], "已被他人修改") {
			t.Fatalf("losing process %d exit=%d output=%q, want a revision-conflict report", i, code, outputs[i])
		}
	}
	if successes == 0 {
		t.Fatal("both concurrent CLI sets failed")
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "jfrog-targets.json"))
	if err != nil {
		t.Fatal(err)
	}
	var final jfrog.Targets
	if err := json.Unmarshal(raw, &final); err != nil {
		t.Fatalf("final settings file is not one complete JSON document: %v", err)
	}
	if final.Revision != successes {
		t.Fatalf("final revision = %d, successful writes = %d (must be equal/continuous)", final.Revision, successes)
	}
	if final.Default != defaults[0] && final.Default != defaults[1] {
		t.Fatalf("final default = %q, want one writer's complete value", final.Default)
	}
	if final.UpdatedVia != "cli" || !strings.HasPrefix(final.UpdatedBy, "cli:") {
		t.Fatalf("final provenance = %+v", final)
	}
}

// item ④: `jfrog-target clear default` returns the
// default template to the factory default (repo_name derived);
// clearing when already factory is a no-op (no write, no audit).
func TestJFrogTargetCLIClearDefault(t *testing.T) {
	cfgPath, dataDir := writeTargetCfg(t)
	if code := run([]string{"jfrog-target", "set", "-config", cfgPath,
		"-default", "vr-test-repo/{批次}/"}); code != 0 {
		t.Fatalf("set exit = %d", code)
	}
	store := jfrog.NewTargetStore(dataDir, "vr-test-repo")
	cur, err := store.Get()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Default != "vr-test-repo/{批次}/" || cur.Revision != 1 {
		t.Fatalf("after set = %+v", cur)
	}
	auditPath := filepath.Join(dataDir, "logs", "audit-"+time.Now().Format("2006-01-02")+".log")
	countAudit := func() int {
		data, err := os.ReadFile(auditPath)
		if err != nil {
			return 0
		}
		n := 0
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "JFrog 目标路径设置") {
				n++
			}
		}
		return n
	}
	if n := countAudit(); n != 1 {
		t.Fatalf("audit lines after set = %d, want 1", n)
	}
	// clear default → factory default "vr-test-repo/", one audit line.
	if code := run([]string{"jfrog-target", "clear", "default", "-config", cfgPath}); code != 0 {
		t.Fatalf("clear default exit = %d", code)
	}
	cur, err = store.Get()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Default != "vr-test-repo/" || cur.Revision != 2 {
		t.Fatalf("after clear default = %+v", cur)
	}
	if n := countAudit(); n != 2 {
		t.Fatalf("audit lines after clear default = %d, want 2", n)
	}
	// clear default again: no-op — revision and audit untouched.
	if code := run([]string{"jfrog-target", "clear", "-config", cfgPath, "default"}); code != 0 {
		t.Fatalf("clear default (no-op) exit = %d", code)
	}
	cur, err = store.Get()
	if err != nil {
		t.Fatal(err)
	}
	if cur.Revision != 2 {
		t.Fatalf("no-op clear default moved revision: %+v", cur)
	}
	if n := countAudit(); n != 2 {
		t.Fatalf("no-op clear default wrote audit: %d lines", n)
	}
}
