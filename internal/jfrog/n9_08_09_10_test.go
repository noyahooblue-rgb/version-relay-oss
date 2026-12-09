package jfrog

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/store"
	"version-relay/internal/users"
)

func TestN9_10_5_ZeroDeleteGate(t *testing.T) {
	for _, bad := range []string{"DELETE", "delete", "POST", "PATCH"} {
		if err := CheckArtifactoryMethod(bad); err == nil {
			t.Fatalf("CheckArtifactoryMethod(%q) should fail", bad)
		}
	}
	for _, ok := range []string{"GET", "HEAD", "PUT"} {
		if err := CheckArtifactoryMethod(ok); err != nil {
			t.Fatalf("CheckArtifactoryMethod(%q) unexpected error: %v", ok, err)
		}
	}
}

func setupPublishFixture(t *testing.T) (*Manager, string, string, string, *[]string) {
	t.Helper()
	stateFile := stubEnv(t)
	root := t.TempDir()
	dataDir := t.TempDir()
	layerRel := "DEMO-PROJ/DEMO-BATCH/正式版本"
	verRel := layerRel + "/DEMO-G-APP_V01.1Y_B44.01"
	verAbs := filepath.Join(root, filepath.FromSlash(verRel))
	if err := os.MkdirAll(verAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verAbs, "demo-app.jar"), []byte("DEMO-APP-V1"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	seals, err := seal.New(filepath.Join(dataDir, "seals"), st, "SHA256SUMS.txt")
	if err != nil {
		t.Fatal(err)
	}
	var audits []string
	var auditMu sync.Mutex
	auditFn := func(user, ip, action, path, result string) {
		auditMu.Lock()
		audits = append(audits, action+"|"+path+"|"+result)
		auditMu.Unlock()
	}
	cli := &Client{Path: buildStub(t), HomeDir: t.TempDir()}
	mgr, err := Open(filepath.Join(dataDir, "jfrog-tasks"), cli, seals, st, "vr-test-repo", auditFn)
	if err != nil {
		t.Fatal(err)
	}
	mgr.UploadBackoff = time.Millisecond
	mgr.CheckNow(context.Background())
	t.Cleanup(mgr.Close)
	return mgr, root, layerRel, stateFile, &audits
}

func waitPipelineState(t *testing.T, mgr *Manager, pid string, wantStates ...string) *PublishPipeline {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := mgr.GetPipeline(pid); ok {
			for _, ws := range wantStates {
				if p.State == ws {
					return p
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	p, _ := mgr.GetPipeline(pid)
	t.Fatalf("timed out waiting for pipeline %s to reach %v (last=%+v)", pid, wantStates, p)
	return nil
}

func TestN9_08_OneClickPublishAutoPublishOffAndThreeMismatchesAndRestartRecovery(t *testing.T) {
	op := users.Operator{Login: "demo-uploader", Name: "演示上传员", IP: "127.0.0.1"}

	// ④ auto_publish = false stops at "sealed" with zero JFrog writes.
	t.Run("AutoPublishOffStopsAtSealed", func(t *testing.T) {
		mgr, _, layerRel, stateFile, _ := setupPublishFixture(t)
		cfg := mgr.PublishConfig()
		cfg.AutoPublish = false
		if err := mgr.SetPublishConfig(cfg); err != nil {
			t.Fatal(err)
		}
		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := waitPipelineState(t, mgr, p.ID, PublishStateSealed)
		if done.State != PublishStateSealed {
			t.Fatalf("state = %s, want sealed", done.State)
		}
		if len(stubLoad(t, stateFile)) != 0 {
			t.Fatal("remote should have zero writes when auto_publish=false")
		}
	})

	// ① Normal one-click publish: seals -> prechecks -> uploads -> reconciles -> published.
	t.Run("NormalOneClickPublish", func(t *testing.T) {
		mgr, _, layerRel, stateFile, _ := setupPublishFixture(t)
		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := waitPipelineState(t, mgr, p.ID, PublishStatePublished)
		if done.State != PublishStatePublished {
			t.Fatalf("state = %s, reason=%s", done.State, done.Reason)
		}
		if len(stubLoad(t, stateFile)) == 0 {
			t.Fatal("expected remote files after one-click publish")
		}
	})

	// ② (a) Remote same-name different content -> needs_action, zero writes.
	t.Run("MismatchDifferentContent", func(t *testing.T) {
		mgr, _, layerRel, stateFile, _ := setupPublishFixture(t)
		// Pre-seed remote with a differing file at the expected target path.
		if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
			t.Fatal(err)
		}
		plan, err := mgr.PlanLayer(layerRel)
		if err != nil {
			t.Fatal(err)
		}
		targetKey := plan.Folders[0].TargetPrefix + "demo-app.jar"
		stubSeed(t, stateFile, map[string]string{targetKey: strings.Repeat("b", 64)})

		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		blocked := waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)
		if blocked.Cleanup == nil || len(blocked.Cleanup.Items) == 0 {
			t.Fatalf("expected cleanup sheet on conflict, got %+v", blocked)
		}
		if stubLoad(t, stateFile)[targetKey] != strings.Repeat("b", 64) {
			t.Fatal("remote file must not be overwritten")
		}
	})

	// ② (b) Remote extra file -> needs_action, zero writes.
	t.Run("MismatchExtraRemoteFile", func(t *testing.T) {
		mgr, _, layerRel, stateFile, _ := setupPublishFixture(t)
		if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
			t.Fatal(err)
		}
		plan, err := mgr.PlanLayer(layerRel)
		if err != nil {
			t.Fatal(err)
		}
		extraKey := plan.Folders[0].TargetPrefix + "stray-extra.jar"
		stubSeed(t, stateFile, map[string]string{extraKey: strings.Repeat("c", 64)})

		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		blocked := waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)
		if blocked.Cleanup == nil || !strings.Contains(blocked.Cleanup.CopyText, "stray-extra.jar") {
			t.Fatalf("expected stray-extra.jar in cleanup sheet, got %+v", blocked.Cleanup)
		}
		if len(stubLoad(t, stateFile)) != 1 {
			t.Fatalf("expected zero remote writes on extra-file block, got %v", stubLoad(t, stateFile))
		}
	})

	// ② (c) Seal hash anomaly -> needs_action, zero writes.
	t.Run("MismatchSealHashAnomaly", func(t *testing.T) {
		mgr, root, layerRel, stateFile, _ := setupPublishFixture(t)
		if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
			t.Fatal(err)
		}
		// Tamper with sealed file on disk.
		tampered := filepath.Join(root, filepath.FromSlash(layerRel+"/DEMO-G-APP_V01.1Y_B44.01/demo-app.jar"))
		_ = os.Chmod(tampered, 0o644)
		if err := os.WriteFile(tampered, []byte("TAMPERED-AFTER-SEAL"), 0o644); err != nil {
			t.Fatal(err)
		}
		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		blocked := waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)
		if !strings.Contains(blocked.Reason, "封版哈希异常") {
			t.Fatalf("expected seal hash anomaly reason, got %q", blocked.Reason)
		}
		if len(stubLoad(t, stateFile)) != 0 {
			t.Fatal("remote must have zero writes on seal hash anomaly")
		}
	})

	// ③ Restart recovery: in-flight "publishing" pipeline never stays zombie and is audited.
	t.Run("RestartRecoveryNoZombieAndAudited", func(t *testing.T) {
		mgr, _, layerRel, _, audits := setupPublishFixture(t)
		inflight := &PublishPipeline{
			ID:        "pub_inflight_test",
			LayerRel:  layerRel,
			User:      op.Login,
			IP:        "127.0.0.1",
			State:     PublishStatePublishing,
			Stage:     StageUploading,
			CreatedAt: time.Now().Add(-time.Minute),
		}
		if err := writeJSONAtomic(filepath.Join(mgr.pipelinesDir(), inflight.ID+".json"), inflight); err != nil {
			t.Fatal(err)
		}
		// Simulate restart recovery.
		mgr.RecoverPipelines()
		got, ok := mgr.GetPipeline(inflight.ID)
		if !ok {
			t.Fatal("recovered pipeline missing")
		}
		if got.State != PublishStateNeedsAction {
			t.Fatalf("recovered state = %s, want needs_action (no zombie publishing)", got.State)
		}
		foundAudit := false
		for _, a := range *audits {
			if strings.HasPrefix(a, "发布恢复|") {
				foundAudit = true
				break
			}
		}
		if !foundAudit {
			t.Fatalf("expected 发布恢复 audit record, got %v", *audits)
		}
	})
}

func TestN9_09_CleanupSheetAutoRecheckResumeAndTimeout(t *testing.T) {
	op := users.Operator{Login: "demo-uploader", Name: "演示上传员", IP: "127.0.0.1"}

	// ①②③ Blocked -> cleanup sheet (copyable, in-repo paths, no secrets) -> admin clears -> auto-recheck resumes -> published.
	t.Run("AutoRecheckResumesAfterAdminCleanup", func(t *testing.T) {
		mgr, root, layerRel, stateFile, _ := setupPublishFixture(t)
		cfg := mgr.PublishConfig()
		cfg.RecheckIntervalSeconds = 1 // fast 1s cycle for test
		if err := mgr.SetPublishConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
			t.Fatal(err)
		}
		plan, err := mgr.PlanLayer(layerRel)
		if err != nil {
			t.Fatal(err)
		}
		targetKey := plan.Folders[0].TargetPrefix + "demo-app.jar"
		stubSeed(t, stateFile, map[string]string{targetKey: strings.Repeat("d", 64)})

		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		blocked := waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)
		if blocked.Cleanup == nil || blocked.Recheck == nil || blocked.Recheck.State != RecheckActive {
			t.Fatalf("expected cleanup sheet + active recheck, got %+v", blocked)
		}
		// ③ Cleanup sheet must NOT contain local absolute path or credentials; must contain in-repo path.
		if strings.Contains(blocked.Cleanup.CopyText, root) {
			t.Fatalf("cleanup sheet leaked local root path: %s", blocked.Cleanup.CopyText)
		}
		if !strings.Contains(blocked.Cleanup.CopyText, targetKey) {
			t.Fatalf("cleanup sheet missing in-repo path %s: %s", targetKey, blocked.Cleanup.CopyText)
		}

		// Simulate Artifactory admin clearing the conflicting remote file.
		stubSeed(t, stateFile, map[string]string{})

		// Next recheck cycle must automatically resume upload + reconcile -> published!
		done := waitPipelineState(t, mgr, p.ID, PublishStatePublished)
		if done.State != PublishStatePublished {
			t.Fatalf("expected published after auto-recheck, got %+v", done)
		}
	})

	// ④ Timeout stops recheck and updates card hint + audit.
	t.Run("RecheckTimeoutStopsAndHints", func(t *testing.T) {
		mgr, _, layerRel, stateFile, audits := setupPublishFixture(t)
		cfg := mgr.PublishConfig()
		cfg.RecheckIntervalSeconds = 1
		if err := mgr.SetPublishConfig(cfg); err != nil {
			t.Fatal(err)
		}
		mgr.SetRecheckMaxDurationForTest(120 * time.Millisecond)

		if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
			t.Fatal(err)
		}
		plan, err := mgr.PlanLayer(layerRel)
		if err != nil {
			t.Fatal(err)
		}
		stubSeed(t, stateFile, map[string]string{plan.Folders[0].TargetPrefix + "demo-app.jar": strings.Repeat("e", 64)})

		p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
		if err != nil {
			t.Fatal(err)
		}
		waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)

		// Wait for timeout expiration.
		deadline := time.Now().Add(3 * time.Second)
		var expired *PublishPipeline
		for time.Now().Before(deadline) {
			cur, _ := mgr.GetPipeline(p.ID)
			if cur != nil && cur.Recheck != nil && cur.Recheck.State == RecheckExpired {
				expired = cur
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if expired == nil {
			t.Fatal("recheck did not expire within timeout")
		}
		if !strings.Contains(expired.Recheck.Hint, "停止复检") {
			t.Fatalf("unexpected expired hint: %q", expired.Recheck.Hint)
		}
		foundAudit := false
		for _, a := range *audits {
			if strings.HasPrefix(a, "自动复检超时|") {
				foundAudit = true
				break
			}
		}
		if !foundAudit {
			t.Fatalf("expected 自动复检超时 audit, got %v", *audits)
		}
	})
}
