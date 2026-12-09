package jfrog

// 0.8.2 decisions batch — jfrog-side tests (③ close-out
// items A/B/C): the all-history layer summary, the summary key
// mapping, and the not-in-manifest extra folder (H2-2).

import (
	"os"
	"path/filepath"
	"testing"
)

// Item A: a layer whose folders are ALL history has no live
// version folders — the summary must be 「没有版本文件夹」
// (never 「全部已上传」, which would wrongly complete release
// step ④), with key no_folders.
func TestV082AllHistoryLayerSummaryNoFolders(t *testing.T) {
	fx := newFixtureBare(t)
	injectTerminalTask(fx, "ghost-task", "V9.9.9Z", OutcomeUploaded)
	// Remove every on-disk folder: they have no task history,
	// so they leave the folder universe entirely and the ghost
	// is the layer's only folder — a history one.
	for _, name := range []string{"V1.2.0A", "V1.2.0B", "V1.2.0C"} {
		if err := os.RemoveAll(filepath.Join(fx.layerAbs, name)); err != nil {
			t.Fatal(err)
		}
	}
	statuses, summary := fx.mgr.FolderStatuses(testLayerRel)
	if len(statuses) != 1 || !statuses[0].History {
		t.Fatalf("statuses = %+v, want exactly one history folder", statuses)
	}
	if summary != "没有版本文件夹" {
		t.Fatalf("summary = %q, want 没有版本文件夹 (an all-history layer must not complete step ④)", summary)
	}
	if key := LayerSummaryKey(summary); key != "no_folders" {
		t.Fatalf("summary key = %q, want no_folders", key)
	}
}

// Item B: the summary → key mapping is total over every
// sentence layerSummary can produce.
func TestV082LayerSummaryKeyMapping(t *testing.T) {
	cases := map[string]string{
		"全部已上传":   "all_uploaded",
		"部分上传":    "partial",
		"进行中":     "in_progress",
		"需处理":     "needs_work",
		"没有版本文件夹": "no_folders",
		"未上传":     "not_uploaded",
	}
	for sentence, want := range cases {
		if got := LayerSummaryKey(sentence); got != want {
			t.Errorf("LayerSummaryKey(%q) = %q, want %q", sentence, got, want)
		}
	}
	// An empty layer (no folders at all) also lands on the
	// no-folders sentence.
	if got := layerSummary(nil, "unsealed"); got != "没有版本文件夹" {
		t.Errorf("layerSummary(nil) = %q, want 没有版本文件夹", got)
	}
}

// Item C (H2-2): a folder on disk but absent from the seal
// manifest IS listed, flagged not_in_manifest, excluded from
// the summary counts — and the seal fingerprint notices the
// extra directory (manifest_stale).
func TestV082ExtraDiskFolderNotInManifest(t *testing.T) {
	fx := newFixture(t) // sealed layer, manifest folders on disk
	extra := filepath.Join(fx.layerAbs, "V9.9.9X")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra, "x.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fs := statusOf(t, fx.mgr, testLayerRel, "V9.9.9X")
	if !fs.NotInManifest {
		t.Fatalf("extra on-disk folder not flagged not_in_manifest: %+v", fs)
	}
	if fs.History {
		t.Fatalf("on-disk folder judged history: %+v", fs)
	}
	if info := fx.seals.LayerStatus(testLayerRel); !info.ManifestStale {
		t.Fatal("layer-status fingerprint does not cover the extra on-disk folder (manifest_stale false)")
	}
	// The extra folder must not pollute the summary: with every
	// manifest folder not yet uploaded the summary stays 未上传
	// either way, so assert the count-sensitive direction — the
	// summary function itself excludes not_in_manifest rows.
	got := layerSummary([]FolderStatus{
		{Name: "A", Status: StatusUploaded},
		{Name: "X", Status: StatusNotUploaded, NotInManifest: true},
	}, "sealed")
	if got != "全部已上传" {
		t.Fatalf("layerSummary with an extra folder = %q, want 全部已上传 (extras excluded)", got)
	}
}
