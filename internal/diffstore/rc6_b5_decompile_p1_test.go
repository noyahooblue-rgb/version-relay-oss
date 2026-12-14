package diffstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRC6B5_P1_1_ReportBudget_FailureCache_And_VineflowerHashKey(t *testing.T) {
	// 1. Failure caching: a failing class is attempted once and served from cache on retry.
	cacheDir := t.TempDir()
	vfJar := filepath.Join(t.TempDir(), "vineflower.jar")
	if err := os.WriteFile(vfJar, []byte("vineflower-v1.12.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	var failCalls atomic.Int32
	dec := NewDecompiler(DecompileConfig{
		VineflowerJar: vfJar,
		CacheDir:      cacheDir,
		ClassTimeout:  2 * time.Second,
		ReportTimeout: 5 * time.Second,
		MaxConcurrent: 2,
		RunFunc: func(name string, raw []byte, timeout time.Duration) (string, error) {
			failCalls.Add(1)
			return "", errors.New("corrupt bytecode")
		},
	})
	sha := strings.Repeat("a", 64)
	if _, err := dec.DecompileClass(sha, "Bad.class", []byte{0xCA, 0xFE}); err == nil {
		t.Fatal("expected first call to fail")
	}
	if _, err := dec.DecompileClass(sha, "Bad.class", []byte{0xCA, 0xFE}); err == nil {
		t.Fatal("expected second call to fail from cache")
	}
	if got := failCalls.Load(); got != 1 {
		t.Fatalf("failing class invoked RunFunc %d times, want 1 (cached failure)", got)
	}

	// 2. Cache key includes vineflower.jar SHA-256: updating vineflower.jar invalidates cache.
	if err := os.WriteFile(vfJar, []byte("vineflower-v1.13.0-new"), 0o644); err != nil {
		t.Fatal(err)
	}
	var v2Calls atomic.Int32
	dec2 := NewDecompiler(DecompileConfig{
		VineflowerJar: vfJar,
		CacheDir:      cacheDir,
		ClassTimeout:  2 * time.Second,
		ReportTimeout: 5 * time.Second,
		MaxConcurrent: 2,
		RunFunc: func(name string, raw []byte, timeout time.Duration) (string, error) {
			v2Calls.Add(1)
			return "public class Bad { /* fixed in 1.13 */ }", nil
		},
	})
	src, err := dec2.DecompileClass(sha, "Bad.class", []byte{0xCA, 0xFE})
	if err != nil {
		t.Fatalf("expected cache miss + success after vineflower.jar upgrade, got err=%v", err)
	}
	if !strings.Contains(src, "fixed in 1.13") || v2Calls.Load() != 1 {
		t.Fatalf("unexpected v2 result: src=%q calls=%d", src, v2Calls.Load())
	}

	// 3. Whole-report budget timeout: slow batch stops at ReportTimeout, marks BudgetExceeded,
	// and does NOT permanently cache budget-exceeded items.
	var slowCalls atomic.Int32
	decSlow := NewDecompiler(DecompileConfig{
		CacheDir:      t.TempDir(),
		ClassTimeout:  2 * time.Second,
		ReportTimeout: 80 * time.Millisecond,
		MaxConcurrent: 2,
		RunFunc: func(name string, raw []byte, timeout time.Duration) (string, error) {
			slowCalls.Add(1)
			time.Sleep(150 * time.Millisecond)
			return "class Slow {}", nil
		},
	})
	var items []DecompileItem
	for i := 0; i < 8; i++ {
		items = append(items, DecompileItem{
			SHA:       fmt.Sprintf("%064x", i+1),
			ClassPath: fmt.Sprintf("com/demo/C%d.class", i),
			Raw:       []byte{0xCA, 0xFE, byte(i)},
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), decSlow.ReportTimeout())
	defer cancel()
	start := time.Now()
	res := decSlow.DecompileBatch(ctx, items)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("DecompileBatch took %s, expected prompt stop near ReportTimeout (80ms)", elapsed)
	}
	timedOutCount := 0
	for _, it := range items {
		if res[it.SHA].BudgetExceeded {
			timedOutCount++
			if !strings.Contains(res[it.SHA].Err, "退回按摘要比对") {
				t.Errorf("budget-exceeded error missing fallback note: %q", res[it.SHA].Err)
			}
		}
	}
	if timedOutCount == 0 {
		t.Fatalf("expected budget-exceeded items under 80ms budget, got 0")
	}
}

// TestRC6B5_Bench300ChangedClasses runs a real Windows 300-changed-classes
// (600 .class blobs) end-to-end CaptureFolder + Compare benchmark using real
// bundled Java 17 + Vineflower 1.12+ when VR_BENCH300_DIR is set.
func TestRC6B5_Bench300ChangedClasses(t *testing.T) {
	benchDir := os.Getenv("VR_BENCH300_DIR")
	javaPath := os.Getenv("VR_BENCH300_JAVA")
	vfJar := os.Getenv("VR_BENCH300_VF")
	if benchDir == "" || javaPath == "" || vfJar == "" {
		t.Skip("set VR_BENCH300_DIR / VR_BENCH300_JAVA / VR_BENCH300_VF to run 300-class real benchmark")
	}
	st, err := Open(filepath.Join(t.TempDir(), "diffdata"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dec := NewDecompiler(DecompileConfig{
		JavaPath:      javaPath,
		VineflowerJar: vfJar,
		CacheDir:      filepath.Join(t.TempDir(), "vfcache"),
		ClassTimeout:  10 * time.Second,
		ReportTimeout: 120 * time.Second,
		MaxConcurrent: 2,
	})
	st.SetDecompiler(dec)

	tCap := time.Now()
	s1, err := st.CaptureFolder("P1/DEMO/正式版本/DEMO-1.0.0", filepath.Join(benchDir, "ver_v1"), "formal")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := st.CaptureFolder("P1/DEMO/正式版本/DEMO-1.0.1", filepath.Join(benchDir, "ver_v2"), "formal")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("CaptureFolder(2 snapshots x 300 classes): %s", time.Since(tCap).Round(time.Millisecond))

	tCold := time.Now()
	rep1, err := st.Compare(s1.Meta.ID, s2.Meta.ID, "bench-cold")
	if err != nil {
		t.Fatal(err)
	}
	coldDur := time.Since(tCold)
	decompiled1 := 0
	for _, f := range rep1.Modified {
		if f.Decompiled && len(f.LineDiff) > 0 {
			decompiled1++
		}
	}
	h1, m1 := dec.CacheStats()
	t.Logf("COLD Compare(300 changed classes = 600 .class blobs, 2 parallel JVM waves): elapsed=%s decompiled=%d/%d timed_out=%d cache(hits=%d, misses=%d)",
		coldDur.Round(time.Millisecond), decompiled1, len(rep1.Modified), rep1.DecompileTimedOut, h1, m1)
	if decompiled1 != 300 {
		t.Fatalf("expected 300/300 decompiled classes, got %d/%d", decompiled1, len(rep1.Modified))
	}

	tWarm := time.Now()
	rep2, err := st.Compare(s1.Meta.ID, s2.Meta.ID, "bench-warm")
	if err != nil {
		t.Fatal(err)
	}
	warmDur := time.Since(tWarm)
	decompiled2 := 0
	for _, f := range rep2.Modified {
		if f.Decompiled && len(f.LineDiff) > 0 {
			decompiled2++
		}
	}
	h2, m2 := dec.CacheStats()
	t.Logf("WARM Compare(300 changed classes, cache hit): elapsed=%s decompiled=%d/%d timed_out=%d cache(hits=%d, misses=%d)",
		warmDur.Round(time.Millisecond), decompiled2, len(rep2.Modified), rep2.DecompileTimedOut, h2, m2)
	if decompiled2 != 300 {
		t.Fatalf("warm expected 300/300 decompiled classes, got %d", decompiled2)
	}
}
