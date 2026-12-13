package diffstore

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeFakeJavaScript(t *testing.T, dir, name, bodyWin, bodyUnix string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		p := filepath.Join(dir, name+".cmd")
		if err := os.WriteFile(p, []byte("@echo off\r\n"+bodyWin+"\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := filepath.Join(dir, name+".sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+bodyUnix+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRC6B5_DecompileDiff_CacheTimeoutConcurrencyFallback(t *testing.T) {
	st := b3Store(t)
	cfg := st.Config()
	cfg.OwnJarPrefixes = []string{"demo-"}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	// 1. Missing tools -> graceful fallback to digest diff with clear note
	decMissing := NewDecompiler(DecompileConfig{
		JavaPath:      filepath.Join(t.TempDir(), "no-java"),
		VineflowerJar: filepath.Join(t.TempDir(), "no-vineflower.jar"),
		CacheDir:      filepath.Join(t.TempDir(), "cache"),
		ClassTimeout:  2 * time.Second,
		MaxConcurrent: 2,
	})
	st.SetDecompiler(decMissing)

	root := t.TempDir()
	v1Dir := filepath.Join(root, "DEMO-P", "DEMO-B1", "正式版本", "DEMO-G-APP_V01.1Y_B01.01")
	v2Dir := filepath.Join(root, "DEMO-P", "DEMO-B1", "正式版本", "DEMO-G-APP_V01.1Y_B02.01")

	makeNestedZip(t, filepath.Join(v1Dir, "demo-app-1.0.jar"), map[string][]byte{
		"BOOT-INF/classes/com/demo/Hello.class": []byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 52, 1},
	})
	makeNestedZip(t, filepath.Join(v2Dir, "demo-app-1.0.jar"), map[string][]byte{
		"BOOT-INF/classes/com/demo/Hello.class": []byte{0xCA, 0xFE, 0xBA, 0xBE, 0, 0, 0, 52, 2},
	})

	s1, err := st.CaptureFolder("DEMO-P/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B01.01", v1Dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := st.CaptureFolder("DEMO-P/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B02.01", v2Dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	repFallback, err := st.Compare(s1.Meta.ID, s2.Meta.ID, "same_batch")
	if err != nil {
		t.Fatal(err)
	}
	var clsDiff *FileDiff
	for i := range repFallback.Modified {
		if strings.HasSuffix(repFallback.Modified[i].Path, "Hello.class") {
			clsDiff = &repFallback.Modified[i]
		}
	}
	if clsDiff == nil {
		t.Fatalf("expected Hello.class in Modified, got %+v", repFallback.Modified)
	}
	if clsDiff.Decompiled {
		t.Fatalf("expected Decompiled=false when tools missing")
	}
	if !strings.Contains(clsDiff.LineDiffNote, "摘要") {
		t.Fatalf("expected fallback note mentioning 摘要, got %q", clsDiff.LineDiffNote)
	}

	// 2. Working decompiler -> produces Java source line diff + hits cache on 2nd compare
	var calls atomic.Int32
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	dec := NewDecompiler(DecompileConfig{
		CacheDir:      filepath.Join(t.TempDir(), "cache2"),
		ClassTimeout:  2 * time.Second,
		MaxConcurrent: 2,
		RunFunc: func(className string, raw []byte, timeout time.Duration) (string, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				old := maxInFlight.Load()
				if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
					break
				}
			}
			calls.Add(1)
			time.Sleep(25 * time.Millisecond)
			if len(raw) > 0 && raw[len(raw)-1] == 1 {
				return "public class Hello {\n    int x = 1;\n}\n", nil
			}
			return "public class Hello {\n    int x = 2;\n}\n", nil
		},
	})
	st.SetDecompiler(dec)

	rep1, err := st.Compare(s1.Meta.ID, s2.Meta.ID, "same_batch")
	if err != nil {
		t.Fatal(err)
	}
	clsDiff = nil
	for i := range rep1.Modified {
		if strings.HasSuffix(rep1.Modified[i].Path, "Hello.class") {
			clsDiff = &rep1.Modified[i]
		}
	}
	if clsDiff == nil || !clsDiff.Decompiled || len(clsDiff.LineDiff) == 0 {
		t.Fatalf("expected Decompiled=true with non-empty LineDiff, got %+v", clsDiff)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 decompile calls on cold cache, got %d", calls.Load())
	}

	// Second compare must hit cache (0 new calls)
	_, err = st.Compare(s1.Meta.ID, s2.Meta.ID, "same_batch")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected cache hit (still 2 calls), got %d", calls.Load())
	}
	hits, _ := dec.CacheStats()
	if hits < 2 {
		t.Fatalf("expected >= 2 cache hits, got %d", hits)
	}

	// 3. Concurrency cap test: launch 6 concurrent distinct classes, maxInFlight must be <= 2
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx byte) {
			defer wg.Done()
			sha := string(make([]byte, 63)) + string([]byte{'a' + idx})
			_, _ = dec.DecompileClass(sha, "C.class", []byte{idx})
		}(byte(i))
	}
	wg.Wait()
	if maxInFlight.Load() > 2 {
		t.Fatalf("concurrency cap violated: maxInFlight=%d, want <= 2", maxInFlight.Load())
	}
}
