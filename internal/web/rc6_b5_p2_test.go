package web

import (
	"testing"

	"version-relay/internal/jfrog"
	"version-relay/internal/seal"
	"version-relay/internal/upload"
)

func TestRC6B5_LegacyP2_ErrorAndProxyFilter(t *testing.T) {
	// P2-1/2: upload.ErrMoveRollbackFailed sentinel must exist
	if upload.ErrMoveRollbackFailed == nil {
		t.Fatal("upload.ErrMoveRollbackFailed must be non-nil")
	}

	// P2-3: task.diag.proxy must be stripped for non-admin users, kept for admin
	task := &jfrog.Task{
		TaskID: "t1",
		Diag: &jfrog.SpeedDiag{
			ViaProxy: true,
			Proxy:    "http://proxy.demo.local:8080",
		},
	}
	nonAdmin := sanitizeTaskForRole(task, false)
	if nonAdmin.Diag == nil {
		t.Fatal("expected Diag non-nil")
	}
	if nonAdmin.Diag.Proxy != "" {
		t.Fatalf("non-admin saw task.Diag.Proxy = %q, want empty", nonAdmin.Diag.Proxy)
	}
	if !nonAdmin.Diag.ViaProxy {
		t.Fatal("non-admin should still see ViaProxy=true")
	}
	adm := sanitizeTaskForRole(task, true)
	if adm.Diag.Proxy != "http://proxy.demo.local:8080" {
		t.Fatalf("admin should keep task.Diag.Proxy, got %q", adm.Diag.Proxy)
	}

	// P2-1: seal.Store.MarkAbnormal method must exist (compile-time check)
	var _ func(*seal.Store, string, string) error = func(st *seal.Store, rel, reason string) error {
		return st.MarkAbnormal(rel, reason)
	}
}
