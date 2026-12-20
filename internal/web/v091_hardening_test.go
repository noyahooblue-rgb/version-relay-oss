package web

// 0.9.1 hardening automated tests:
//   - D1: POST /api/v1/seal idempotent semantics on already-sealed versions
//     (publish=false returns 200 OK current state; publish=true starts publish
//     idempotently without re-seal error or returns active/published pipeline).
//   - P-2: multi-initiator "等 N 人" HTTP boundary verification on /api/jfrog/latest.
//   - Transport fallback: jfrog.transport: cli config wiring back to 0.8.6 CLI mode.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/jfrog"
)

func createV091TestToken(t *testing.T, srv *Server, ck *http.Cookie, csrf string) string {
	t.Helper()
	rec := doAuthPOST(t, srv, "/api/admin/tokens/create",
		`{"name":"v091-hardening-bot","scopes":["ingest","seal","publish","read"],"allowed_ips":["192.0.2.1"],"ttl_days":30}`,
		ck, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("create token = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token     apitoken.Record `json:"token"`
		Plaintext string          `json:"plaintext"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Plaintext == "" {
		t.Fatalf("decode token: %v / %s", err, rec.Body.String())
	}
	return out.Plaintext
}

func doV091API(srv *Server, method, target, body, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = "192.0.2.1:23456"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func ingestDemoVersionV1(t *testing.T, srv *Server, tok, targetVer string) {
	t.Helper()
	payload := []byte("v091-hardening-demo-artifact\n")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	ingestBody := fmt.Sprintf(`{"target_path":%q,"idempotency_key":"v091-idem","files":[{"rel":"demo-app.jar","size":%d,"sha256":%q}]}`,
		targetVer, len(payload), wantSHA)
	r1 := doV091API(srv, http.MethodPost, "/api/v1/ingest", ingestBody, tok)
	if r1.Code != http.StatusCreated {
		t.Fatalf("ingest create = %d: %s", r1.Code, r1.Body.String())
	}
	var sResp struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(r1.Body.Bytes(), &sResp); err != nil || sResp.SessionID == "" {
		t.Fatalf("decode session: %v / %s", err, r1.Body.String())
	}
	rPut := doV091API(srv, http.MethodPut, "/api/v1/ingest/"+sResp.SessionID+"/files/demo-app.jar", string(payload), tok)
	if rPut.Code != http.StatusOK {
		t.Fatalf("ingest put = %d: %s", rPut.Code, rPut.Body.String())
	}
	rDone := doV091API(srv, http.MethodPost, "/api/v1/ingest/"+sResp.SessionID+"/complete", "", tok)
	if rDone.Code != http.StatusOK {
		t.Fatalf("ingest complete = %d: %s", rDone.Code, rDone.Body.String())
	}
}

// D1 test #1: POST /api/v1/seal with publish=false on an already-sealed version
// MUST return 200 OK with current status (no 409 error) and already_sealed=true.
func TestD1SealAlreadySealedPublishFalseReturnsCurrentState(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	tok := createV091TestToken(t, srv, ck, csrf)

	targetVer := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B91.01"
	ingestDemoVersionV1(t, srv, tok, targetVer)

	// First seal (publish=false) -> 200 OK, already_sealed=false.
	s1 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, targetVer), tok)
	if s1.Code != http.StatusOK {
		t.Fatalf("first seal = %d: %s", s1.Code, s1.Body.String())
	}
	var j1 apiV1Job
	if err := json.Unmarshal(s1.Body.Bytes(), &j1); err != nil {
		t.Fatalf("decode first seal: %v", err)
	}
	if j1.Status != "sealed" || j1.ManifestSHA256 == "" || j1.FileCount != 1 || j1.AlreadySealed {
		t.Fatalf("unexpected first seal response: %+v", j1)
	}

	// Second seal (publish=false) on already-sealed version -> 200 OK (not 409),
	// returning current status + manifest_sha256 + already_sealed=true.
	s2 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, targetVer), tok)
	if s2.Code != http.StatusOK {
		t.Fatalf("second seal (publish=false) = %d, want 200: %s", s2.Code, s2.Body.String())
	}
	var j2 apiV1Job
	if err := json.Unmarshal(s2.Body.Bytes(), &j2); err != nil {
		t.Fatalf("decode second seal: %v", err)
	}
	if j2.Status != "sealed" || !j2.AlreadySealed {
		t.Fatalf("expected status=sealed and already_sealed=true, got %+v", j2)
	}
	if j2.ManifestSHA256 != j1.ManifestSHA256 || j2.FileCount != j1.FileCount {
		t.Fatalf("manifest mismatch on idempotent seal: first=%+v second=%+v", j1, j2)
	}

	// Polling /api/v1/jobs/{job_id} for the idempotent job also returns 200 OK.
	jr := doV091API(srv, http.MethodGet, "/api/v1/jobs/"+j2.JobID, "", tok)
	if jr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/jobs/%s = %d: %s", j2.JobID, jr.Code, jr.Body.String())
	}
	// Allow detached post-seal diff snapshot goroutine to settle before TempDir cleanup.
	time.Sleep(200 * time.Millisecond)
}

// D1 test #2: POST /api/v1/seal with publish=true on an already-sealed version
// MUST skip re-sealing, start publish idempotently (202 Accepted), and subsequent
// publish=true calls on the published layer MUST return the existing pipeline
// idempotently without launching a duplicate publish.
func TestD1SealAlreadySealedPublishTrueStartsPublishIdempotently(t *testing.T) {
	srv, _, _ := newM4Server(t)
	// Grant admin role to m2User so we can create an API token via admin endpoint.
	ck := login(t, srv)
	csrf := csrfFor(t, srv, ck)

	// Enable auto_publish with CLI stub so one-click publish runs end-to-end to published.
	cfgRec := doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":true,"recheck_interval_seconds":600,"recheck_max_hours":24}`, ck, csrf)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("publish config set = %d: %s", cfgRec.Code, cfgRec.Body.String())
	}
	tok := createV091TestToken(t, srv, ck, csrf)

	// Layer already has V1.0.0-demo under layerRelOf; seal it first with publish=false.
	s1 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, layerRelOf), tok)
	if s1.Code != http.StatusOK {
		t.Fatalf("initial seal = %d: %s", s1.Code, s1.Body.String())
	}

	// Now call POST /api/v1/seal with publish=true on the already-sealed layer:
	// must NOT fail with ErrAlreadySealed; must return 202 Accepted and publish cleanly.
	p1 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, layerRelOf), tok)
	if p1.Code != http.StatusAccepted {
		t.Fatalf("publish=true on sealed layer = %d, want 202: %s", p1.Code, p1.Body.String())
	}
	var j1 apiV1Job
	if err := json.Unmarshal(p1.Body.Bytes(), &j1); err != nil {
		t.Fatalf("decode publish response: %v", err)
	}
	if !j1.AlreadySealed || j1.PipelineID == "" {
		t.Fatalf("expected already_sealed=true and non-empty pipeline_id, got %+v", j1)
	}

	// Poll /api/v1/jobs/{job_id} until published.
	deadline := time.Now().Add(20 * time.Second)
	var finalStatus string
	for time.Now().Before(deadline) {
		jr := doV091API(srv, http.MethodGet, "/api/v1/jobs/"+j1.JobID, "", tok)
		if jr.Code != http.StatusOK {
			t.Fatalf("poll job = %d: %s", jr.Code, jr.Body.String())
		}
		var jb map[string]any
		_ = json.Unmarshal(jr.Body.Bytes(), &jb)
		if st, _ := jb["status"].(string); st != "" && st != jfrog.PublishStatePublishing {
			finalStatus = st
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalStatus != jfrog.PublishStatePublished {
		t.Fatalf("pipeline final status = %q, want %q", finalStatus, jfrog.PublishStatePublished)
	}

	// Calling POST /api/v1/seal (publish=true) again on the already-published layer
	// returns 202 Accepted idempotently with the same pipeline_id (no duplicate run).
	p2 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, layerRelOf), tok)
	if p2.Code != http.StatusAccepted {
		t.Fatalf("second publish=true = %d, want 202: %s", p2.Code, p2.Body.String())
	}
	var j2 apiV1Job
	if err := json.Unmarshal(p2.Body.Bytes(), &j2); err != nil {
		t.Fatalf("decode second publish: %v", err)
	}
	if j2.PipelineID != j1.PipelineID || j2.Status != jfrog.PublishStatePublished || !j2.AlreadySealed {
		t.Fatalf("idempotent publish mismatch: first=%+v second=%+v", j1, j2)
	}

	// And publish=false now reports the latest status ("published") with 200 OK.
	s3 := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, layerRelOf), tok)
	if s3.Code != http.StatusOK {
		t.Fatalf("publish=false after published = %d, want 200: %s", s3.Code, s3.Body.String())
	}
	var j3 apiV1Job
	_ = json.Unmarshal(s3.Body.Bytes(), &j3)
	if j3.Status != jfrog.PublishStatePublished || !j3.AlreadySealed {
		t.Fatalf("publish=false after published got %+v, want status=published & already_sealed=true", j3)
	}
}

// P-2 traceability closure: verify multi-initiator completion ("等 N 人") at the
// HTTP boundary (/api/jfrog/latest) when two different uploaders finish two
// folders of the same sealed layer across separate tasks.
func TestP2MultiInitiatorUploadCompletionHTTP(t *testing.T) {
	srv, root, _ := newM4Server(t)
	// Add a second folder under the same layer before sealing.
	secondDir := filepath.Join(root, filepath.FromSlash(layerRelOf), "V1.0.1-demo")
	if err := os.MkdirAll(secondDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondDir, "extra.bin"), []byte("second-folder-payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := srv.Users().SetDisplayName(m2User, "上传员甲（示例）"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Users().Add("uploader-b", "Pass-Beta-091!", 8); err != nil {
		t.Fatal(err)
	}
	if err := srv.Users().SetDisplayName("uploader-b", "上传员乙（示例）"); err != nil {
		t.Fatal(err)
	}
	seedLayerSeal(t, srv, layerRelOf)

	// Uploader A uploads folder 1 (V1.0.0-demo).
	ckA := login(t, srv)
	csrfA := csrfFor(t, srv, ckA)
	planA := decodeJSON(t, authedReq(t, srv, "/api/jfrog/plan",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, layerRelOf)), ckA, writeHeaders(ckA, csrfA)))
	upA := authedReq(t, srv, "/api/jfrog/upload",
		strings.NewReader(fmt.Sprintf(`{"path":%q,"folders":["V1.0.0-demo"],"plan_digest":%q}`, layerRelOf, planA["plan_digest"])),
		ckA, writeHeaders(ckA, csrfA))
	if upA.Code != http.StatusAccepted {
		t.Fatalf("upload A = %d: %s", upA.Code, upA.Body.String())
	}
	if doneA := pollJFrogTask(t, srv, ckA, csrfA, decodeJSON(t, upA)["task_id"].(string)); doneA["state"] != "done" {
		t.Fatalf("task A = %v", doneA)
	}

	// Uploader B logs in from 192.0.2.2 and uploads folder 2 (V1.0.1-demo), completing the layer.
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=uploader-b&password=Pass-Beta-091%21&next=/browse/"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Origin", "http://example.com")
	loginReq.RemoteAddr = "192.0.2.2:34567"
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login uploader-b = %d: %s", loginRec.Code, loginRec.Body.String())
	}
	var ckB *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == "vr_session" {
			ckB = c
		}
	}
	if ckB == nil {
		t.Fatal("missing session cookie for uploader-b")
	}
	browseB := httptest.NewRequest(http.MethodGet, "/browse/", nil)
	browseB.RemoteAddr = "192.0.2.2:34567"
	browseB.AddCookie(ckB)
	browseBRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(browseBRec, browseB)
	m := csrfRe.FindStringSubmatch(browseBRec.Body.String())
	if m == nil {
		t.Fatalf("browse page for uploader-b missing csrf: %s", browseBRec.Body.String()[:min(300, browseBRec.Body.Len())])
	}
	csrfB := m[1]
	postB := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.RemoteAddr = "192.0.2.2:34567"
		req.AddCookie(ckB)
		req.Header.Set("Origin", "http://example.com")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrfB)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	planB := decodeJSON(t, postB("/api/jfrog/plan", fmt.Sprintf(`{"path":%q}`, layerRelOf)))
	upB := postB("/api/jfrog/upload", fmt.Sprintf(`{"path":%q,"folders":["V1.0.1-demo"],"plan_digest":%q}`, layerRelOf, planB["plan_digest"]))
	if upB.Code != http.StatusAccepted {
		t.Fatalf("upload B = %d: %s", upB.Code, upB.Body.String())
	}
	if doneB := pollJFrogTask(t, srv, ckA, csrfA, decodeJSON(t, upB)["task_id"].(string)); doneB["state"] != "done" {
		t.Fatalf("task B = %v", doneB)
	}

	// /api/jfrog/latest must now report completer = Uploader B, initiator_count = 2,
	// and initiator_names containing both uploaders (driving the UI "等 2 人" badge).
	rec := authedReq(t, srv, "/api/jfrog/latest",
		strings.NewReader(fmt.Sprintf(`{"path":%q}`, layerRelOf)), ckA, writeHeaders(ckA, csrfA))
	if rec.Code != http.StatusOK {
		t.Fatalf("latest = %d: %s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	comp, ok := body["upload_completion"].(map[string]any)
	if !ok {
		t.Fatalf("upload_completion missing: %v", body)
	}
	if comp["completer_name"] != "上传员乙（示例）" || comp["completer_login"] != "uploader-b" {
		t.Fatalf("completer = %v, want 上传员乙（示例）/uploader-b", comp)
	}
	if int(comp["initiator_count"].(float64)) != 2 {
		t.Fatalf("initiator_count = %v, want 2", comp["initiator_count"])
	}
	names, _ := comp["initiator_names"].([]any)
	if len(names) != 2 {
		t.Fatalf("initiator_names = %v, want 2 entries", names)
	}
	joined := fmt.Sprintf("%v", names)
	if !strings.Contains(joined, "上传员甲（示例）") || !strings.Contains(joined, "上传员乙（示例）") {
		t.Fatalf("initiator_names missing expected uploaders: %v", names)
	}
}

// decision A (0.9.1): independent "publish" API token scope.
//   - Old token without "publish" (persisted on disk before upgrade) -> 403 + audit on publish=true; publish=false still 200.
//   - Token with only "publish" (no "seal") -> 403 + audit on publish=true and publish=false.
//   - Token with both "seal" + "publish" -> 202 Accepted, starts publish cleanly.
//   - Admin page renders publish scope checkbox with "可触发推送 JFrog".
func TestDecisionA_PublishScopeAuthMatrix(t *testing.T) {
	srv, _, dataDir := newM4Server(t)
	ck := login(t, srv)
	csrf := csrfFor(t, srv, ck)

	cfgRec := doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":true,"recheck_interval_seconds":600,"recheck_max_hours":24}`, ck, csrf)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("publish config set = %d: %s", cfgRec.Code, cfgRec.Body.String())
	}

	mint := func(name string, scopesJSON string) string {
		rec := doAuthPOST(t, srv, "/api/admin/tokens/create",
			fmt.Sprintf(`{"name":%q,"scopes":%s,"allowed_ips":["192.0.2.1"],"ttl_days":30}`, name, scopesJSON),
			ck, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("create token %s = %d: %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			Plaintext string `json:"plaintext"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Plaintext == "" {
			t.Fatalf("decode token %s: %v", name, err)
		}
		return out.Plaintext
	}

	// 1. Legacy token (only ingest/seal/read, no publish) — also verify reloading from disk does NOT auto-grant publish.
	legacyTok := mint("legacy-no-publish", `["ingest","seal","read"]`)
	reloaded, err := apitoken.Open(filepath.Join(dataDir, "api_tokens.json"))
	if err != nil {
		t.Fatalf("reload token store: %v", err)
	}
	if _, code, st := reloaded.Verify(legacyTok, "192.0.2.1", apitoken.ScopePublish); st != http.StatusForbidden || code != "scope_denied" {
		t.Fatalf("reloaded legacy token should NOT have publish scope: status=%d code=%s", st, code)
	}

	// Legacy token: publish=true -> 403 scope_denied; publish=false -> 200 OK.
	rLegacyPub := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, layerRelOf), legacyTok)
	if rLegacyPub.Code != http.StatusForbidden || !strings.Contains(rLegacyPub.Body.String(), `"scope_denied"`) {
		t.Fatalf("legacy token publish=true = %d: %s, want 403 scope_denied", rLegacyPub.Code, rLegacyPub.Body.String())
	}
	rLegacySeal := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, layerRelOf), legacyTok)
	if rLegacySeal.Code != http.StatusOK {
		t.Fatalf("legacy token publish=false = %d: %s, want 200", rLegacySeal.Code, rLegacySeal.Body.String())
	}

	// 2. Token with ONLY publish (no seal) -> 403 on both publish=true and publish=false.
	pubOnlyTok := mint("publish-only-no-seal", `["publish","read"]`)
	rPubOnly := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, layerRelOf), pubOnlyTok)
	if rPubOnly.Code != http.StatusForbidden || !strings.Contains(rPubOnly.Body.String(), `"scope_denied"`) {
		t.Fatalf("publish-only token publish=true = %d: %s, want 403 scope_denied", rPubOnly.Code, rPubOnly.Body.String())
	}
	rPubOnlySeal := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":false}`, layerRelOf), pubOnlyTok)
	if rPubOnlySeal.Code != http.StatusForbidden {
		t.Fatalf("publish-only token publish=false = %d: %s, want 403", rPubOnlySeal.Code, rPubOnlySeal.Body.String())
	}

	// 3. Token with BOTH seal + publish -> 202 Accepted and starts publish cleanly.
	bothTok := mint("seal-and-publish", `["seal","publish","read"]`)
	rBoth := doV091API(srv, http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, layerRelOf), bothTok)
	if rBoth.Code != http.StatusAccepted {
		t.Fatalf("seal+publish token publish=true = %d: %s, want 202", rBoth.Code, rBoth.Body.String())
	}
	var job apiV1Job
	_ = json.Unmarshal(rBoth.Body.Bytes(), &job)
	if job.PipelineID == "" {
		t.Fatalf("expected non-empty pipeline_id, got %+v", job)
	}

	// Verify both 403 rejections were written to the audit log (without leaking plaintext).
	logFiles, _ := filepath.Glob(filepath.Join(dataDir, "logs", "*.log"))
	var allLogs strings.Builder
	for _, lf := range logFiles {
		b, _ := os.ReadFile(lf)
		allLogs.Write(b)
	}
	auditStr := allLogs.String()
	if !strings.Contains(auditStr, "token:legacy-no-publish") || !strings.Contains(auditStr, "token:publish-only-no-seal") || !strings.Contains(auditStr, "code=scope_denied") {
		t.Fatalf("audit logs missing 403 scope_denied records for rejected tokens; files=%v", logFiles)
	}
	if strings.Contains(auditStr, legacyTok) || strings.Contains(auditStr, pubOnlyTok) || strings.Contains(auditStr, bothTok) {
		t.Fatal("API token plaintext leaked to audit logs!")
	}

	// 4. Admin page loads the redesigned admin bundle carrying the publish scope option with clear JFrog push copy.
	admReq := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	admReq.RemoteAddr = "192.0.2.1:12345"
	admReq.AddCookie(ck)
	admRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(admRec, admReq)
	if admRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/users = %d", admRec.Code)
	}
	admHTML := admRec.Body.String()
	if !strings.Contains(admHTML, `/static/dist/admin.js`) {
		t.Fatalf("admin page missing /static/dist/admin.js bundle reference")
	}
	jsReq := httptest.NewRequest(http.MethodGet, "/static/dist/admin.js", nil)
	jsReq.RemoteAddr = "192.0.2.1:12345"
	jsReq.AddCookie(ck)
	jsRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(jsRec, jsReq)
	if jsRec.Code != http.StatusOK {
		t.Fatalf("GET /static/dist/admin.js = %d", jsRec.Code)
	}
	admJS := jsRec.Body.String()
	if !strings.Contains(admJS, `"publish"`) || !strings.Contains(admJS, "可触发推送 JFrog") {
		t.Fatalf("admin bundle missing publish scope option or JFrog push copy")
	}
}
