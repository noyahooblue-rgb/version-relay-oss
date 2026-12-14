package diffstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildFakeJava compiles a tiny cross-platform fake java binary into t.TempDir()
// whose behavior is controlled by FAKE_VF_MODE:
//   - "crash": exits 1 without producing any .java output (simulates JVM crash/OOM/AV lock)
//   - "partial": exits 0, writes .java only for files named Good.class, skips Bad.class
//   - "ok": exits 0, writes .java for every .class found under inDir
func buildFakeJava(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := `package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	mode := os.Getenv("FAKE_VF_MODE")
	if mode == "crash" {
		os.Stderr.WriteString("simulated JVM crash / OOM\n")
		os.Exit(1)
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	inDir := os.Args[len(os.Args)-2]
	outDir := os.Args[len(os.Args)-1]
	_ = filepath.WalkDir(inDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".class") {
			return nil
		}
		if mode == "partial" && strings.EqualFold(d.Name(), "Bad.class") {
			return nil
		}
		rel, err := filepath.Rel(inDir, p)
		if err != nil {
			return nil
		}
		outFile := filepath.Join(outDir, strings.TrimSuffix(rel, filepath.Ext(rel))+".java")
		_ = os.MkdirAll(filepath.Dir(outFile), 0o755)
		_ = os.WriteFile(outFile, []byte("public class "+strings.TrimSuffix(d.Name(), ".class")+" {}\n"), 0o644)
		return nil
	})
}
`
	mainGo := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainGo, []byte(src), 0o644); err != nil {
		t.Fatalf("write fake java source: %v", err)
	}
	binName := "fake-java"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(dir, binName)
	cmd := exec.Command("go", "build", "-o", binPath, mainGo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake java: %v\n%s", err, string(out))
	}
	return binPath
}

// TestDecompileBatchWholeJVMFailNotCached verifies b8w7qjwc #508 B1:
// when the whole JVM run fails (non-timeout, e.g. crash/OOM), classes in that wave
// must NOT be written into permanent error cache, so a subsequent run succeeds.
func TestDecompileBatchWholeJVMFailNotCached(t *testing.T) {
	fakeJava := buildFakeJava(t)
	tmp := t.TempDir()
	vfJar := filepath.Join(tmp, "vineflower.jar")
	if err := os.WriteFile(vfJar, []byte("fake-vf-jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(tmp, "cache")

	d := NewDecompiler(DecompileConfig{
		JavaPath:      fakeJava,
		VineflowerJar: vfJar,
		CacheDir:      cacheDir,
		ClassTimeout:  10 * time.Second,
		ReportTimeout: 30 * time.Second,
		MaxConcurrent: 1,
	})
	items := []DecompileItem{
		{SHA: "sha-jvm-crash-a1111111111111", ClassPath: "com/demo/Alpha.class", Raw: []byte{0xCA, 0xFE, 0xBA, 0xBE}},
		{SHA: "sha-jvm-crash-b2222222222222", ClassPath: "com/demo/Beta.class", Raw: []byte{0xCA, 0xFE, 0xBA, 0xBE}},
	}

	// Wave 1: JVM crashes (non-zero exit, non-timeout).
	t.Setenv("FAKE_VF_MODE", "crash")
	res1 := d.DecompileBatch(context.Background(), items)
	for _, it := range items {
		r := res1[it.SHA]
		if r.Err == "" {
			t.Fatalf("expected error on JVM crash for %s", it.ClassPath)
		}
		if r.BudgetExceeded {
			t.Fatalf("expected non-timeout failure for %s, got BudgetExceeded=true", it.ClassPath)
		}
	}

	// Wave 2: JVM is healthy again; must NOT hit poisoned error cache and must succeed.
	t.Setenv("FAKE_VF_MODE", "ok")
	res2 := d.DecompileBatch(context.Background(), items)
	if d.hits.Load() != 0 {
		t.Fatalf("whole-JVM crash was written to error cache (hits=%d, want 0)", d.hits.Load())
	}
	for _, it := range items {
		r := res2[it.SHA]
		if r.Err != "" || !strings.Contains(r.Src, "public class") {
			t.Fatalf("expected retry after JVM crash to succeed for %s, got src=%q err=%q", it.ClassPath, r.Src, r.Err)
		}
	}
}

// TestDecompileBatchCleanExitMissingClassCached verifies the second half of B1:
// when the JVM exits cleanly (exit 0) but a specific class produces no .java output,
// that per-class failure IS written to error cache.
func TestDecompileBatchCleanExitMissingClassCached(t *testing.T) {
	fakeJava := buildFakeJava(t)
	tmp := t.TempDir()
	vfJar := filepath.Join(tmp, "vineflower.jar")
	if err := os.WriteFile(vfJar, []byte("fake-vf-jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(tmp, "cache")

	d := NewDecompiler(DecompileConfig{
		JavaPath:      fakeJava,
		VineflowerJar: vfJar,
		CacheDir:      cacheDir,
		ClassTimeout:  10 * time.Second,
		ReportTimeout: 30 * time.Second,
		MaxConcurrent: 1,
	})
	items := []DecompileItem{
		{SHA: "sha-clean-good-111111111111", ClassPath: "com/demo/Good.class", Raw: []byte{0xCA, 0xFE, 0xBA, 0xBE}},
		{SHA: "sha-clean-bad-2222222222222", ClassPath: "com/demo/Bad.class", Raw: []byte{0xCA, 0xFE, 0xBA, 0xBE}},
	}

	t.Setenv("FAKE_VF_MODE", "partial")
	res1 := d.DecompileBatch(context.Background(), items)
	if res1[items[0].SHA].Err != "" || !strings.Contains(res1[items[0].SHA].Src, "Good") {
		t.Fatalf("expected Good.class to succeed, got %+v", res1[items[0].SHA])
	}
	if res1[items[1].SHA].Err == "" {
		t.Fatalf("expected Bad.class to fail when no .java produced")
	}

	// Second call: both Good.class (success) and Bad.class (clean-exit per-class failure) must hit cache.
	t.Setenv("FAKE_VF_MODE", "ok")
	hitsBefore := d.hits.Load()
	res2 := d.DecompileBatch(context.Background(), items)
	if d.hits.Load()-hitsBefore != 2 {
		t.Fatalf("expected both Good and clean-exit Bad to hit cache (got %d hits, want 2)", d.hits.Load()-hitsBefore)
	}
	if res2[items[1].SHA].Err == "" {
		t.Fatalf("expected cached error for Bad.class on second call, got %+v", res2[items[1].SHA])
	}
}
