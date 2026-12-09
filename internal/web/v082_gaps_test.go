package web

// 0.8.2 backend gaps batch (界面批次第 1 页集成登记的后端字段缺口):
//  1. FolderStatus 补 last_user_name / last_user_ip（下发口径依
//     口径 2-3/H4：匿名只见显示名，登录名与 IP 仅登录态下发）；
//     layer-status 补 sealed_by_name。
//  2. Hero 计数口径统一：已封版按封版清单、未封版按磁盘实存，
//     登录/匿名一致（layer-status 未封版下发磁盘 folders；浏览
//     页与 /api/list 已封版层剔除清单外文件夹条目）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"version-relay/internal/users"
)

// ---------- gap 1: folder status operator identity ----------

func TestN04V082GapsFolderStatusOperatorIdentity(t *testing.T) {
	srv, _, _ := newM4Server(t)
	if err := srv.Users().SetDisplayName(m2User, "上传员甲（示例）"); err != nil {
		t.Fatal(err)
	}
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	seedLayerSeal(t, srv, layerRelOf)

	rec := authedReq(t, srv, "/api/jfrog/plan", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("plan = %d: %s", rec.Code, rec.Body.String())
	}
	plan := decodeJSON(t, rec)
	body := fmt.Sprintf(`{"path":%q,"folders":["V1.0.0-demo"],"plan_digest":%q}`, layerRelOf, plan["plan_digest"])
	rec = authedReq(t, srv, "/api/jfrog/upload", strings.NewReader(body), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload = %d: %s", rec.Code, rec.Body.String())
	}
	if done := pollJFrogTask(t, srv, cookie, csrf, decodeJSON(t, rec)["task_id"].(string)); done["state"] != "done" {
		t.Fatalf("task = %v", done)
	}

	// Logged in: the full §13.9 identity is served — login name,
	// display name and IP (the test client is 192.0.2.1).
	rec = authedReq(t, srv, "/api/jfrog/latest", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("latest = %d: %s", rec.Code, rec.Body.String())
	}
	rows, ok := decodeJSON(t, rec)["folder_status"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("folder_status = %v", decodeJSON(t, rec)["folder_status"])
	}
	row := rows[0].(map[string]any)
	if row["last_user"] != m2User || row["last_user_name"] != "上传员甲（示例）" || row["last_user_ip"] != "192.0.2.1" {
		t.Fatalf("status row identity = %v, want last_user=%s + name + ip", row, m2User)
	}

	// Anonymous serving rule (2-3/H4): stripping keeps ONLY the
	// display name — the login and IP keys vanish from the JSON.
	statuses, _ := srv.JFrog().FolderStatuses(layerRelOf)
	raw, err := json.Marshal(stripFolderStatusIdentity(statuses, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{`"last_user":`, `"last_user_ip"`, m2User, "192.0.2.1"} {
		if strings.Contains(string(raw), banned) {
			t.Fatalf("anonymous folder_status leaks %q: %s", banned, raw)
		}
	}
	if !strings.Contains(string(raw), `"last_user_name":"上传员甲（示例）"`) {
		t.Fatalf("anonymous folder_status lost the display name: %s", raw)
	}
	// Logged-in serving is untouched by the stripper.
	raw, err = json.Marshal(stripFolderStatusIdentity(statuses, true))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"last_user":"`+m2User+`"`) || !strings.Contains(string(raw), `"last_user_ip":"192.0.2.1"`) {
		t.Fatalf("logged-in folder_status lost identity fields: %s", raw)
	}
	// And the endpoint itself stays login-gated.
	rec = doReq(t, srv, http.MethodPost, "/api/jfrog/latest", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), nil)
	if rec.Code == http.StatusOK {
		t.Fatal("anonymous /api/jfrog/latest answered 200")
	}
}

// ---------- gap 1b: layer-status sealed_by_name ----------

func TestN02V082GapsLayerStatusSealedByName(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	op := users.Operator{Login: "demo-user-a-ops", Name: "DEMO-USER-A（示例）", IP: "192.0.2.44"}
	if _, _, err := srv.Seals().SealLayerBy(layerRelOf, op, nil); err != nil {
		t.Fatalf("seal layer: %v", err)
	}
	rec := authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
		fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
	if rec.Code != http.StatusOK {
		t.Fatalf("layer-status = %d: %s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON(t, rec)
	if resp["sealed_by"] != "demo-user-a-ops" || resp["sealed_by_name"] != "DEMO-USER-A（示例）" {
		t.Fatalf("layer-status sealer = %v / %v, want login + display name", resp["sealed_by"], resp["sealed_by_name"])
	}
}

// ---------- gap 2: folder count口径统一 ----------

func TestV082GapsFolderCountUnified(t *testing.T) {
	srv, root, _ := newM4Server(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	layerAbs := filepath.Join(root, filepath.FromSlash(layerRelOf))

	layerStatus := func() map[string]any {
		t.Helper()
		rec := authedReq(t, srv, "/api/seal/layer-status", strings.NewReader(
			fmt.Sprintf(`{"path":%q}`, layerRelOf)), cookie, writeHeaders(cookie, csrf))
		if rec.Code != http.StatusOK {
			t.Fatalf("layer-status = %d: %s", rec.Code, rec.Body.String())
		}
		return decodeJSON(t, rec)
	}
	folderNames := func(resp map[string]any) []string {
		t.Helper()
		raw, ok := resp["folders"].([]any)
		if !ok {
			t.Fatalf("folders missing/not a list: %v", resp["folders"])
		}
		names := []string{}
		for _, f := range raw {
			names = append(names, f.(map[string]any)["name"].(string))
		}
		return names
	}
	listDirs := func(headers map[string]string) []string {
		t.Helper()
		rec := doReq(t, srv, http.MethodGet, "/api/list?path="+layerRelOf, nil, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("list = %d: %s", rec.Code, rec.Body.String())
		}
		names := []string{}
		for _, e := range decodeJSON(t, rec)["entries"].([]any) {
			m := e.(map[string]any)
			if m["dir"] == true {
				names = append(names, m["name"].(string))
			}
		}
		return names
	}
	authedHeaders := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}

	// Unsealed: layer-status folders follow the disk, including
	// an empty folder (a version folder on disk, never in a
	// manifest).
	if names := folderNames(layerStatus()); len(names) != 1 || names[0] != "V1.0.0-demo" {
		t.Fatalf("unsealed layer-status folders = %v, want [V1.0.0-demo]", names)
	}
	emptyDir := filepath.Join(layerAbs, "V2.0.0-empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resp := layerStatus()
	names := folderNames(resp)
	if len(names) != 2 || names[1] != "V2.0.0-empty" {
		t.Fatalf("unsealed layer-status folders with empty dir = %v, want V1.0.0-demo + V2.0.0-empty", names)
	}
	for _, f := range resp["folders"].([]any) {
		m := f.(map[string]any)
		if m["name"] == "V2.0.0-empty" && m["file_count"].(float64) != 0 {
			t.Fatalf("empty dir file_count = %v, want 0", m["file_count"])
		}
	}
	if err := os.Remove(emptyDir); err != nil {
		t.Fatal(err)
	}

	// Seal, then add an out-of-band folder on disk: it is not a
	// manifest member and must not be counted anywhere.
	seedLayerSeal(t, srv, layerRelOf)
	extraDir := filepath.Join(layerAbs, "V9.9.9-extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extraDir, "extra.txt"), []byte("out-of-band\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if names := folderNames(layerStatus()); len(names) != 1 || names[0] != "V1.0.0-demo" {
		t.Fatalf("sealed layer-status folders = %v, want manifest only [V1.0.0-demo]", names)
	}
	if names := listDirs(nil); len(names) != 1 || names[0] != "V1.0.0-demo" {
		t.Fatalf("anonymous list dirs = %v, want [V1.0.0-demo] (manifest口径)", names)
	}
	if names := listDirs(authedHeaders); len(names) != 1 || names[0] != "V1.0.0-demo" {
		t.Fatalf("logged-in list dirs = %v, want [V1.0.0-demo] (manifest口径)", names)
	}
	rec := doReq(t, srv, http.MethodGet, "/browse/"+escaped(layerRelOf), nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous browse = %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "V1.0.0-demo") || strings.Contains(body, "V9.9.9-extra") {
		t.Fatal("anonymous browse entries disagree with the manifest count口径")
	}
}
