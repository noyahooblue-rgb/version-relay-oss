package seal

// Redesign v2 batch 5: timings of the publish-path verification on a
// realistic sealed layer. Opt-in (VR_PERF=1) because it writes a few
// hundred MB; the read-count tests in redesign_verify_test.go are the
// CI gate.

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"version-relay/internal/hashcache"
)

func TestRedesignPerfPublishVerify(t *testing.T) {
	if os.Getenv("VR_PERF") != "1" {
		t.Skip("VR_PERF=1 to run")
	}
	folders, files, mb := 10, 20, 2 // default 400 MB, 200 files
	if v, err := strconv.Atoi(os.Getenv("VR_PERF_MB")); err == nil {
		mb = v
	}
	ss, root := newLayerStore(t)
	cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	ss.SetHashCache(cache)
	buf := make([]byte, mb<<20)
	for f := 0; f < folders; f++ {
		for i := 0; i < files; i++ {
			_, _ = rand.Read(buf)
			abs := filepath.Join(root, filepath.FromSlash(fmt.Sprintf("%s/V1.%d.0/demo-%03d.bin", testLayer, f, i)))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(abs, buf, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	total := int64(folders*files*mb) << 20
	start := time.Now()
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	report := func(name string, d time.Duration, bytes int64) {
		t.Logf("%-34s %9.1f ms  %8.0f MB/s", name, float64(d.Microseconds())/1000, float64(bytes)/(1<<20)/d.Seconds())
	}
	report("seal (cold cache)", time.Since(start), total)

	start = time.Now()
	if d, err := ss.VerifyLayer(testLayer); err != nil || !d.OK {
		t.Fatalf("full verify: %+v %v", d, err)
	}
	report("VerifyLayer full (whole layer)", time.Since(start), total)

	if q, ok := any(ss).(interface {
		VerifyLayerQuick(string) (*LayerDiff, error)
	}); ok {
		before := ContentReads()
		start = time.Now()
		if d, err := q.VerifyLayerQuick(testLayer); err != nil || !d.OK {
			t.Fatalf("quick verify: %+v %v", d, err)
		}
		report("VerifyLayerQuick (whole layer)", time.Since(start), total)
		t.Logf("VerifyLayerQuick content reads: %d", ContentReads()-before)
	}

	one := int64(files*mb) << 20
	start = time.Now()
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.0.0"}); err != nil {
		t.Fatal(err)
	}
	report("VerifyFoldersRecheck 1 folder", time.Since(start), one)
	start = time.Now()
	if err := ss.VerifyFoldersRecheck(testLayer, []string{"V1.0.0", "V1.1.0", "V1.2.0", "V1.3.0"}); err != nil {
		t.Fatal(err)
	}
	report("VerifyFoldersRecheck 4 folders", time.Since(start), 4*one)
}
