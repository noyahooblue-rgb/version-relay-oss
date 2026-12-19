package jfrog

// Redesign v2 batch 5: one-click publish of an already-sealed layer
// used to re-read the WHOLE layer (every version ever sealed there)
// before publishing, one file at a time. It now verifies the layer by
// file identity and reads only the folders it actually sends (the
// pre-upload recheck, which stays a full read).

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"version-relay/internal/hashcache"
	"version-relay/internal/seal"
	"version-relay/internal/users"
)

func b5SealedLayer(t *testing.T) (*Manager, string, string) {
	t.Helper()
	mgr, root, layerRel, stateFile, _ := setupPublishFixture(t)
	cache, err := hashcache.Open(filepath.Join(t.TempDir(), "hashcache.db"))
	if err != nil {
		t.Fatal(err)
	}
	mgr.seals.SetHashCache(cache)
	for v := 0; v < 6; v++ {
		for f := 0; f < 5; f++ {
			p := filepath.Join(root, filepath.FromSlash(fmt.Sprintf("%s/DEMO-G-APP_V01.1Y_B%02d.01/part-%d.bin", layerRel, 10+v, f)))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(fmt.Sprintf("DEMO-%d-%d", v, f)), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, _, err := mgr.seals.SealLayer(layerRel, "demo-uploader"); err != nil {
		t.Fatal(err)
	}
	return mgr, layerRel, stateFile
}

var b5Op = users.Operator{Login: "demo-uploader", Name: "演示上传员", IP: "127.0.0.1"}

func TestRedesignB5PublishSealedLayerReadsNoUnsentFile(t *testing.T) {
	mgr, layerRel, stateFile := b5SealedLayer(t)
	cfg := mgr.PublishConfig()
	cfg.AutoPublish = false // stop right after the integrity check
	if err := mgr.SetPublishConfig(cfg); err != nil {
		t.Fatal(err)
	}
	before := seal.ContentReads()
	p, _, err := mgr.StartOneClickPublish(b5Op, "127.0.0.1", layerRel, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitPipelineState(t, mgr, p.ID, PublishStateSealed)
	if got := seal.ContentReads() - before; got != 0 {
		t.Fatalf("publishing an unchanged sealed layer read %d files before upload, want 0", got)
	}
	if len(stubLoad(t, stateFile)) != 0 {
		t.Fatal("auto publish off: remote must have zero writes")
	}
}

func TestRedesignB5PublishReadsOnlySentFolder(t *testing.T) {
	mgr, layerRel, stateFile := b5SealedLayer(t)
	before := seal.ContentReads()
	p, _, err := mgr.StartOneClickPublish(b5Op, "127.0.0.1", layerRel, []string{"DEMO-G-APP_V01.1Y_B12.01"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitPipelineState(t, mgr, p.ID, PublishStatePublished, PublishStateNeedsAction)
	if done.State != PublishStatePublished {
		t.Fatalf("pipeline = %s (%s)", done.State, done.Reason)
	}
	if got := seal.ContentReads() - before; got != 5 {
		t.Fatalf("publish read %d files, want 5 (the sent folder's full pre-upload recheck only)", got)
	}
	if n := len(stubLoad(t, stateFile)); n != 5 {
		t.Fatalf("remote got %d files, want the 5 of the sent folder", n)
	}
}

func TestRedesignB5PublishSealedLayerStillCatchesChangedFile(t *testing.T) {
	mgr, layerRel, stateFile := b5SealedLayer(t)
	abs, err := mgr.layerAbs(layerRel)
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(abs, "DEMO-G-APP_V01.1Y_B13.01", "part-2.bin")
	fi, _ := os.Stat(victim)
	_ = os.Chmod(victim, 0o644)
	b, _ := os.ReadFile(victim)
	b[0] ^= 0x20 // same size
	if err := os.WriteFile(victim, b, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(victim, fi.ModTime(), fi.ModTime()) // mtime put back
	p, _, err := mgr.StartOneClickPublish(b5Op, "127.0.0.1", layerRel, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := waitPipelineState(t, mgr, p.ID, PublishStatePublished, PublishStateNeedsAction)
	if done.State != PublishStateNeedsAction {
		t.Fatalf("pipeline = %s, want needs-action on a changed file", done.State)
	}
	if len(stubLoad(t, stateFile)) != 0 {
		t.Fatal("a changed file must stop the publish with zero remote writes")
	}
	if lr := mgr.seals.LayerRecordOf(layerRel); lr == nil || lr.State != seal.StateAbnormal {
		t.Fatalf("layer state = %+v, want abnormal", lr)
	}
}
