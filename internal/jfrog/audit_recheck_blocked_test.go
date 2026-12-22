package jfrog

import (
	"testing"
	"time"

	"version-relay/internal/seal"
)

// TestAuditFailedRecheckBlocksNeverUploaded: a failed recheck found
// different files under the folder's target. The card said so only when
// this site had uploaded the same content before; a version never
// uploaded kept showing 未上传, without the list of files.
func TestAuditFailedRecheckBlocksNeverUploaded(t *testing.T) {
	const target, digest = "demo-repo/V1/", "d1"
	list := []Mismatch{{Rel: "V1/app.jar"}}
	rc := func(target, digest string, passed bool) *recheckRecord {
		return &recheckRecord{Target: target, Digest: digest, Passed: passed, At: time.Now(), Mismatches: list}
	}
	older := &FolderResult{Outcome: OutcomeUploaded, TargetPrefix: target, Digest: "d0"}
	for _, c := range []struct {
		name string
		h    folderHistory
		rc   *recheckRecord
		want string
	}{
		{"never uploaded", folderHistory{}, rc(target, digest, false), StatusBlocked},
		{"older content uploaded", folderHistory{successHere: older}, rc(target, digest, false), StatusBlocked},
		{"recheck passed", folderHistory{}, rc(target, digest, true), StatusNotUploaded},
		{"recheck of other content", folderHistory{}, rc(target, "d0", false), StatusNotUploaded},
		{"recheck of another target", folderHistory{}, rc("demo-repo/V0/", digest, false), StatusNotUploaded},
		{"no recheck", folderHistory{}, nil, StatusNotUploaded},
	} {
		fs := deriveOne("V1", target, digest, seal.StateSealed, c.h, c.rc)
		if fs.Status != c.want {
			t.Errorf("%s: %s, want %s", c.name, fs.Status, c.want)
		}
		if c.want == StatusBlocked && (fs.Blocked == nil || len(fs.Blocked.Mismatches) != 1) {
			t.Errorf("%s: no file list", c.name)
		}
	}
	if fs := deriveOne("V1", target, digest, seal.StateUnsealed, folderHistory{}, rc(target, digest, false)); fs.Status != StatusNotUploadable {
		t.Errorf("unsealed layer: %s", fs.Status)
	}
}
