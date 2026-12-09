package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/jfrog"
)

func TestN9_08_09_10_PublishWebEndpointsAndAutoPublishToggle(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)

	// 1. Admin publish config get/set: verify default auto_publish=true, transport="http", interval=600, max_hours=24.
	gRec := doAuthPOST(t, srv, "/api/admin/publish/config/get", `{}`, ck, csrf)
	if gRec.Code != http.StatusOK {
		t.Fatalf("publish config get = %d: %s", gRec.Code, gRec.Body.String())
	}
	var gBody struct {
		OK     bool                `json:"ok"`
		Config jfrog.PublishConfig `json:"config"`
	}
	if err := json.Unmarshal(gRec.Body.Bytes(), &gBody); err != nil {
		t.Fatal(err)
	}
	if !gBody.Config.AutoPublish || gBody.Config.RecheckIntervalSeconds != 600 || gBody.Config.RecheckMaxHours != 24 {
		t.Fatalf("unexpected default publish config: %+v", gBody.Config)
	}

	// Disable auto_publish via admin endpoint (N9-08 ④).
	setRec := doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":false,"recheck_interval_seconds":30,"recheck_max_hours":24}`, ck, csrf)
	if setRec.Code != http.StatusOK {
		t.Fatalf("publish config set = %d: %s", setRec.Code, setRec.Body.String())
	}

	// Prepare a clean depth-2 layer folder with one fictional version folder.
	layerRel := "DEMO-PROJ/DEMO-BATCH/正式版本"
	verAbs := filepath.Join(root, filepath.FromSlash(layerRel+"/DEMO-G-APP_V01.1Y_B44.01"))
	if err := os.MkdirAll(verAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(verAbs, "demo-app.jar"), []byte("DEMO-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Start one-click publish via POST /api/publish/start.
	stRec := doAuthPOST(t, srv, "/api/publish/start", `{"path":"`+layerRel+`"}`, ck, csrf)
	if stRec.Code != http.StatusOK {
		t.Fatalf("publish start = %d: %s", stRec.Code, stRec.Body.String())
	}
	var stBody struct {
		OK       bool                   `json:"ok"`
		Pipeline *jfrog.PublishPipeline `json:"pipeline"`
	}
	if err := json.Unmarshal(stRec.Body.Bytes(), &stBody); err != nil || stBody.Pipeline == nil {
		t.Fatalf("decode publish start: %v / %s", err, stRec.Body.String())
	}

	// Poll POST /api/publish/status until state == "sealed" (because auto_publish=false).
	deadline := time.Now().Add(10 * time.Second)
	var finalState string
	for time.Now().Before(deadline) {
		pRec := doAuthPOST(t, srv, "/api/publish/status", `{"id":"`+stBody.Pipeline.ID+`"}`, ck, csrf)
		if pRec.Code != http.StatusOK {
			t.Fatalf("publish status = %d: %s", pRec.Code, pRec.Body.String())
		}
		var pBody struct {
			Found    bool                   `json:"found"`
			Pipeline *jfrog.PublishPipeline `json:"pipeline"`
		}
		if err := json.Unmarshal(pRec.Body.Bytes(), &pBody); err != nil {
			t.Fatal(err)
		}
		if pBody.Found && pBody.Pipeline != nil && pBody.Pipeline.State != jfrog.PublishStatePublishing {
			finalState = pBody.Pipeline.State
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalState != jfrog.PublishStateSealed {
		t.Fatalf("final publish state = %q, want %q when auto_publish=false", finalState, jfrog.PublishStateSealed)
	}
}
