package web

import (
	"encoding/json"
	"strings"
	"testing"

	"version-relay/internal/seal"
)

// 0.8.6 item 2: the seal result carries sidecar_warning as its
// own field, set exactly when the fixed text is in the warnings.
func TestApplySealResultSidecarWarning(t *testing.T) {
	rec := &seal.LayerRecord{FileCount: 3, TotalSize: 30, Folders: []seal.FolderDigest{{Name: "v1"}}}
	orig := "远端比对附属数据写入失败（首次预检将自动补算）: boom"

	// Two failed writes: original warning kept + fixed text + field.
	var failed sealTask
	applySealResult(&failed, rec, []string{orig, seal.SidecarWarningText})
	if failed.SidecarWarning != "首次上传前需补算，会较慢" {
		t.Fatalf("SidecarWarning = %q", failed.SidecarWarning)
	}
	if len(failed.Warnings) != 2 || failed.Warnings[0] != orig {
		t.Fatalf("original warning must be kept: %v", failed.Warnings)
	}
	if failed.FileCount != 3 || failed.FolderCount != 1 || failed.TotalSize != 30 {
		t.Fatalf("result fields lost: %+v", failed)
	}
	raw, err := json.Marshal(&failed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"sidecar_warning":"首次上传前需补算，会较慢"`) {
		t.Fatalf("json lacks sidecar_warning: %s", raw)
	}

	// A clean seal (or only a read-only warning) has no field at all.
	var clean sealTask
	applySealResult(&clean, rec, []string{"a.txt 设置只读失败: x"})
	if clean.SidecarWarning != "" {
		t.Fatalf("unexpected SidecarWarning %q", clean.SidecarWarning)
	}
	raw, _ = json.Marshal(&clean)
	if strings.Contains(string(raw), "sidecar_warning") {
		t.Fatalf("sidecar_warning must be omitted when empty: %s", raw)
	}
}
