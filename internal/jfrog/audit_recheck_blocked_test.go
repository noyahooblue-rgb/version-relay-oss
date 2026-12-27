package jfrog

import (
	"errors"
	"strings"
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

// A file held by another program stops the push without a word about
// differing content.
func TestReasonForUnreadableFile(t *testing.T) {
	got := humanReason(OutcomeFailed, "执行前重验不通过，已拒绝启动上传：读取版本 V1 里的文件失败（sharing violation），可能正被其他程序占用；"+seal.SealUnchanged+"，请稍后重试")
	if strings.Contains(got, "不一致") || !strings.Contains(got, seal.SealUnchanged) {
		t.Error(got)
	}
	if got := humanReason(OutcomeFailed, "执行前重验不通过，已拒绝启动上传：V1 与清单不一致"); !strings.Contains(got, "不一致") {
		t.Error(got)
	}
	if got := sealCheckReason(errors.New("可能正被其他程序占用；" + seal.SealUnchanged)); strings.Contains(got, "校验失败") {
		t.Error(got)
	}
	if got := sealCheckReason(errors.New("x")); !strings.Contains(got, "校验失败") {
		t.Error(got)
	}
}
