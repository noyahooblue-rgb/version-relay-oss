package seal

// 0.8.2 ghost-folder close-out, H2-2 confirmation: 「校验完整性」
// (VerifyLayer) must discover a folder that exists on disk but
// not in the seal manifest (封版后拷入) and move the layer to
// abnormal. Before this test the behaviour was only implied by
// the file-level diff; this pins it at folder granularity.

import (
	"strings"
	"testing"
)

func TestV082VerifyLayerDetectsExtraFolderAbnormal(t *testing.T) {
	ss, root := newLayerStore(t)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	// A folder copied in behind the seal's back: on disk, not
	// in the manifest.
	writeFile(t, root, testLayer+"/V9.9.9-extra/smuggled.bin", "XXXX")

	diff, err := ss.VerifyLayer(testLayer)
	if err != nil {
		t.Fatal(err)
	}
	if diff.OK {
		t.Fatalf("verify passed with an extra folder on disk: %+v", diff)
	}
	found := false
	for _, rel := range diff.Extra {
		if strings.HasPrefix(rel, "V9.9.9-extra/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diff.Extra = %v, want the extra folder's files listed", diff.Extra)
	}
	if info := ss.LayerStatus(testLayer); info.State != StateAbnormal {
		t.Fatalf("after verify with extra folder: state = %s, want abnormal", info.State)
	}
}
