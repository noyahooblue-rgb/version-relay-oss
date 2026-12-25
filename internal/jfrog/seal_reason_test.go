package jfrog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/users"
)

// A manifest that no longer matches its record was reported as "存在 0
// 处不一致", which reads as if nothing were wrong.
func TestPublishNamesADamagedManifest(t *testing.T) {
	for name, c := range map[string]struct {
		harm func(string) error
		want string
	}{
		"changed": {func(p string) error { return os.WriteFile(p, []byte("tampered\n"), 0o644) }, "对不上"},
		"missing": {os.Remove, "不见了"},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, root, layerRel, stateFile, _ := setupPublishFixture(t)
			op := users.Operator{Login: "demo-admin", Name: "演示管理员", IP: "127.0.0.1"}
			if _, _, err := mgr.seals.SealLayer(layerRel, op.Display()); err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(root, filepath.FromSlash(layerRel), "SHA256SUMS.txt")
			_ = os.Chmod(manifest, 0o644)
			if err := c.harm(manifest); err != nil {
				t.Fatal(err)
			}
			p, _, err := mgr.StartOneClickPublish(op, "127.0.0.1", layerRel, nil)
			if err != nil {
				t.Fatal(err)
			}
			blocked := waitPipelineState(t, mgr, p.ID, PublishStateNeedsAction)
			if !strings.Contains(blocked.Reason, c.want) || strings.Contains(blocked.Reason, "0 处") {
				t.Fatalf("reason = %q", blocked.Reason)
			}
			if len(stubLoad(t, stateFile)) != 0 {
				t.Fatal("nothing may be written to the remote")
			}
		})
	}
}
