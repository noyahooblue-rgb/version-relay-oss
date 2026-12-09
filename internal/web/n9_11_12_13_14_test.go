package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"version-relay/internal/apitoken"
	"version-relay/internal/jfrog"
)

func TestN9_11_HomeChainsSearchPermalinksLatestAnd10kPerformance(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layerRel := "DEMO-PROJ/DEMO-BATCH/正式版本"
	v1Rel := layerRel + "/DEMO-G-APP_V01.1Y_B44.01"
	v2Rel := layerRel + "/DEMO-G-APP_V01.1Y_B44.02"
	unrecRel := layerRel + "/hotfix-special-drop"

	for _, rel := range []string{v1Rel, unrecRel} {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(abs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(abs, "demo-app.jar"), []byte("V1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// ① Home chains list recognized latest versions, ③ excluding unrecognized versions.
	srv.refreshSearchIndex(true)
	cRec := doAuthGET(t, srv, "/api/home/chains", nil, "")
	if cRec.Code != http.StatusOK {
		t.Fatalf("/api/home/chains = %d: %s", cRec.Code, cRec.Body.String())
	}
	var cBody struct {
		Chains []ChainLatestSummary `json:"chains"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &cBody); err != nil {
		t.Fatal(err)
	}
	if len(cBody.Chains) != 1 || cBody.Chains[0].VersionName != "DEMO-G-APP_V01.1Y_B44.01" {
		t.Fatalf("unexpected home chains: %+v", cBody.Chains)
	}
	latestURL := cBody.Chains[0].LatestURL

	// ③ Unrecognized version IS searchable even though excluded from home chains.
	sRec := doAuthGET(t, srv, "/api/search?q=hotfix-special", nil, "")
	if sRec.Code != http.StatusOK || !strings.Contains(sRec.Body.String(), "hotfix-special-drop") {
		t.Fatalf("unrecognized version not found in search: %d %s", sRec.Code, sRec.Body.String())
	}

	// Permalink /p/<ver_rel> redirects to /browse/<ver_rel>/ and landing page returns 200.
	pRec := doAuthGET(t, srv, "/p/"+v1Rel, nil, "")
	if pRec.Code != http.StatusFound || func() string { u, _ := url.PathUnescape(pRec.Header().Get("Location")); return u }() != "/browse/"+v1Rel+"/" {
		t.Fatalf("permalink redirect = %d loc=%q", pRec.Code, pRec.Header().Get("Location"))
	}
	if pLand := doAuthGET(t, srv, pRec.Header().Get("Location"), nil, ""); pLand.Code != http.StatusOK {
		t.Fatalf("permalink landing %s = %d, want 200", pRec.Header().Get("Location"), pLand.Code)
	}

	// ② Publishing a newer version B44.02 makes the SAME /latest/<chain> URL point to B44.02!
	v2Abs := filepath.Join(root, filepath.FromSlash(v2Rel))
	if err := os.MkdirAll(v2Abs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2Abs, "demo-app.jar"), []byte("V2"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(10 * time.Second)
	_ = os.Chtimes(v2Abs, future, future)

	lRec := doAuthGET(t, srv, latestURL, nil, "")
	if lRec.Code != http.StatusFound || func() string { u, _ := url.PathUnescape(lRec.Header().Get("Location")); return u }() != "/browse/"+v2Rel+"/" {
		t.Fatalf("latest bookmark after B44.02 = %d loc=%q, want /browse/%s/", lRec.Code, lRec.Header().Get("Location"), v2Rel)
	}
	if lLand := doAuthGET(t, srv, lRec.Header().Get("Location"), nil, ""); lLand.Code != http.StatusOK {
		t.Fatalf("latest landing %s = %d, want 200", lRec.Header().Get("Location"), lLand.Code)
	}

	// ④ 10,000 versions search latency <= 1 second!
	entries := make([]SearchIndexEntry, 10000)
	for i := 0; i < 10000; i++ {
		ver := fmt.Sprintf("DEMO-G-SVC%02d_V01.1Y_B%04d.01", i%20, i)
		entries[i] = SearchIndexEntry{
			VersionName: ver,
			VersionRel:  "DEMO-PROJ/DEMO-BATCH/正式版本/" + ver,
			ChainKey:    fmt.Sprintf("DEMO-PROJ|DEMO-BATCH|正式版本|G|SVC%02d", i%20),
			Files:       []string{"demo-service.jar", "upgrade.sql"},
			Classes:     []string{fmt.Sprintf("com/demo/Service%04d.class", i)},
		}
	}
	srv.SeedSearchEntriesForTest(entries)
	hits, elapsed := srv.SearchVersions("Service9876", 20)
	t.Logf("N9-11 ④ 10,000-version search elapsed=%v, hits=%d", elapsed, len(hits))
	if len(hits) != 1 || hits[0].Kind != "class" {
		t.Fatalf("expected 1 class hit for Service9876, got %+v", hits)
	}
	if elapsed > time.Second {
		t.Fatalf("10k search took %v, exceeds 1s limit", elapsed)
	}
}

func TestN9_12_CopyDownloadCommandsDynamicHostAndCurlResumeSHA256(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01/demo-pkg.bin"
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("DEMO-RESUME-DATA-0123456789\n"), 2048)
	if err := os.WriteFile(abs, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	// ② Commands use page origin dynamically (no hardcoded IP).
	psCmd, curlCmd := BuildDownloadCommands("https://relay.demo.internal:8443", "/dl/"+rel, "demo-pkg.bin", wantSHA)
	if !strings.Contains(psCmd, "https://relay.demo.internal:8443/dl/"+rel) || !strings.Contains(psCmd, "Get-FileHash") || !strings.Contains(psCmd, "AddRange") {
		t.Fatalf("invalid PowerShell 5.1 command: %s", psCmd)
	}
	if !strings.Contains(curlCmd, "https://relay.demo.internal:8443/dl/"+rel) || !strings.Contains(curlCmd, "curl -C -") || !strings.Contains(curlCmd, wantSHA) {
		t.Fatalf("invalid curl command: %s", curlCmd)
	}

	// ① Real curl resume + sha256sum verification against httptest server.
	if _, err := exec.LookPath("curl"); err == nil {
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()
		work := t.TempDir()
		// Seed partial file (first 1024 bytes) to exercise -C - HTTP Range resume.
		partial := filepath.Join(work, "demo-pkg.bin")
		if err := os.WriteFile(partial, payload[:1024], 0o644); err != nil {
			t.Fatal(err)
		}
		_, realCurl := BuildDownloadCommands(ts.URL, "/dl/"+rel, "demo-pkg.bin", wantSHA)
		cmd := exec.Command("sh", "-c", realCurl)
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("real curl resume+sha256 failed: %v\n%s", err, string(out))
		}
	}
}

func TestN9_13_OpenAPIV1FullWorkflowSecurityAndSpecSync(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)

	// Disable auto_publish so seal+publish finishes cleanly without external Artifactory.
	_ = doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":false,"recheck_interval_seconds":600,"recheck_max_hours":24}`, ck, csrf)

	// 1. Admin creates full-scope API token (plaintext shown once).
	cRec := doAuthPOST(t, srv, "/api/admin/tokens/create",
		`{"name":"demo-release-bot","scopes":["ingest","seal","publish","read"],"allowed_ips":["192.0.2.1"],"ttl_days":90}`, ck, csrf)
	if cRec.Code != http.StatusOK {
		t.Fatalf("create token = %d: %s", cRec.Code, cRec.Body.String())
	}
	var cBody struct {
		Token     apitoken.Record `json:"token"`
		Plaintext string          `json:"plaintext"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &cBody); err != nil || cBody.Plaintext == "" {
		t.Fatalf("decode create token: %v / %s", err, cRec.Body.String())
	}
	tok := cBody.Plaintext

	// ⑤ Token plaintext MUST NOT appear on disk or in audit logs.
	tokRaw, _ := os.ReadFile(filepath.Join(dataDir, "api_tokens.json"))
	if strings.Contains(string(tokRaw), tok) {
		t.Fatal("API token plaintext leaked to api_tokens.json!")
	}

	doV1 := func(method, target, body, bearer, remoteIP string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if remoteIP != "" {
			req.RemoteAddr = remoteIP + ":12345"
		} else {
			req.RemoteAddr = "192.0.2.1:12345"
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// ② Auth matrix: missing token -> 401, wrong IP -> 403, web session cookie without Bearer -> 401.
	if r := doV1(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", "", "", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("missing token = %d, want 401", r.Code)
	}
	if r := doV1(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", "", tok, "198.51.100.7"); r.Code != http.StatusForbidden {
		t.Fatalf("wrong IP = %d, want 403", r.Code)
	}
	// Web cookie alone MUST NOT authenticate /api/v1/*.
	cookieReq := httptest.NewRequest(http.MethodGet, "/api/v1/versions/DEMO-PROJ/DEMO-BATCH/正式版本", nil)
	cookieReq.AddCookie(ck)
	cookieRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cookieRec, cookieReq)
	if cookieRec.Code != http.StatusUnauthorized {
		t.Fatalf("web session cookie on /api/v1 = %d, want 401", cookieRec.Code)
	}

	// Read-only token denied on /api/v1/ingest -> 403.
	roRec := doAuthPOST(t, srv, "/api/admin/tokens/create",
		`{"name":"demo-ro-bot","scopes":["read"],"ttl_days":30}`, ck, csrf)
	var roBody struct {
		Token     apitoken.Record `json:"token"`
		Plaintext string          `json:"plaintext"`
	}
	_ = json.Unmarshal(roRec.Body.Bytes(), &roBody)
	if r := doV1(http.MethodPost, "/api/v1/ingest", `{"target_path":"DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01","files":[{"rel":"a.jar","size":1,"sha256":"`+strings.Repeat("a", 64)+`"}]}`, roBody.Plaintext, ""); r.Code != http.StatusForbidden {
		t.Fatalf("read-only token on ingest = %d, want 403", r.Code)
	}

	// ④ Ingest + Idempotency replay + Resume upload + Hash mismatch + Complete + Seal + Job poll.
	payload := []byte("DEMO-API-V1-JAR-CONTENT-1234567890")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])
	targetVer := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01"

	ingestBody := fmt.Sprintf(`{"target_path":%q,"idempotency_key":"idem-001","files":[{"rel":"demo-app.jar","size":%d,"sha256":%q}]}`,
		targetVer, len(payload), wantSHA)
	i1 := doV1(http.MethodPost, "/api/v1/ingest", ingestBody, tok, "")
	if i1.Code != http.StatusCreated {
		t.Fatalf("ingest create = %d: %s", i1.Code, i1.Body.String())
	}
	var i1Resp struct {
		SessionID string `json:"session_id"`
		Replayed  bool   `json:"replayed"`
	}
	_ = json.Unmarshal(i1.Body.Bytes(), &i1Resp)

	// Idempotent replay returns same session_id with replayed=true.
	i2 := doV1(http.MethodPost, "/api/v1/ingest", ingestBody, tok, "")
	var i2Resp struct {
		SessionID string `json:"session_id"`
		Replayed  bool   `json:"replayed"`
	}
	_ = json.Unmarshal(i2.Body.Bytes(), &i2Resp)
	if i2.Code != http.StatusOK || i2Resp.SessionID != i1Resp.SessionID || !i2Resp.Replayed {
		t.Fatalf("idempotency replay failed: code=%d resp=%+v", i2.Code, i2Resp)
	}

	// Upload wrong bytes first -> complete returns 422 hash_mismatch.
	pBad := doV1(http.MethodPut, "/api/v1/ingest/"+i1Resp.SessionID+"/files/demo-app.jar", "WRONG-BYTES", tok, "")
	if pBad.Code != http.StatusOK {
		t.Fatalf("put bad = %d: %s", pBad.Code, pBad.Body.String())
	}
	cBad := doV1(http.MethodPost, "/api/v1/ingest/"+i1Resp.SessionID+"/complete", "", tok, "")
	if cBad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("complete with hash mismatch = %d, want 422: %s", cBad.Code, cBad.Body.String())
	}

	// Upload in two chunks using ?offset= resume!
	half := len(payload) / 2
	p1 := doV1(http.MethodPut, "/api/v1/ingest/"+i1Resp.SessionID+"/files/demo-app.jar?offset=0", string(payload[:half]), tok, "")
	p2 := doV1(http.MethodPut, fmt.Sprintf("/api/v1/ingest/%s/files/demo-app.jar?offset=%d", i1Resp.SessionID, half), string(payload[half:]), tok, "")
	if p1.Code != http.StatusOK || p2.Code != http.StatusOK {
		t.Fatalf("resumed upload failed: p1=%d p2=%d", p1.Code, p2.Code)
	}
	cOK := doV1(http.MethodPost, "/api/v1/ingest/"+i1Resp.SessionID+"/complete", "", tok, "")
	if cOK.Code != http.StatusOK {
		t.Fatalf("ingest complete = %d: %s", cOK.Code, cOK.Body.String())
	}

	// ④ 409 case #2: unsealed target already has same-name file with different content.
	diffBody := fmt.Sprintf(`{"target_path":%q,"files":[{"rel":"demo-app.jar","size":5,"sha256":%q}]}`, targetVer, strings.Repeat("f", 64))
	if r := doV1(http.MethodPost, "/api/v1/ingest", diffBody, tok, ""); r.Code != http.StatusConflict {
		t.Fatalf("unsealed file conflict = %d, want 409: %s", r.Code, r.Body.String())
	}

	// Seal with publish=true -> returns job_id, poll /api/v1/jobs/{id} until sealed (since auto_publish=false).
	sRec := doV1(http.MethodPost, "/api/v1/seal", fmt.Sprintf(`{"path":%q,"publish":true}`, targetVer), tok, "")
	if sRec.Code != http.StatusAccepted {
		t.Fatalf("v1 seal = %d: %s", sRec.Code, sRec.Body.String())
	}
	var jobResp struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(sRec.Body.Bytes(), &jobResp)
	deadline := time.Now().Add(10 * time.Second)
	var jobStatus string
	for time.Now().Before(deadline) {
		jRec := doV1(http.MethodGet, "/api/v1/jobs/"+jobResp.JobID, "", tok, "")
		var jb map[string]any
		_ = json.Unmarshal(jRec.Body.Bytes(), &jb)
		if st, _ := jb["status"].(string); st != "" && st != jfrog.PublishStatePublishing {
			jobStatus = st
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if jobStatus != jfrog.PublishStateSealed {
		t.Fatalf("job final status = %q, want sealed", jobStatus)
	}

	// ④ 409 case #1: sealed version rejects re-ingest with 409.
	reIng := fmt.Sprintf(`{"target_path":%q,"files":[{"rel":"new.jar","size":1,"sha256":%q}]}`, targetVer, strings.Repeat("1", 64))
	if r := doV1(http.MethodPost, "/api/v1/ingest", reIng, tok, ""); r.Code != http.StatusConflict {
		t.Fatalf("sealed re-ingest = %d, want 409: %s", r.Code, r.Body.String())
	}

	// Version status endpoint works.
	vRec := doV1(http.MethodGet, "/api/v1/versions/"+targetVer, "", tok, "")
	if vRec.Code != http.StatusOK || !strings.Contains(vRec.Body.String(), `"manifest_sha256"`) {
		t.Fatalf("version status = %d: %s", vRec.Code, vRec.Body.String())
	}

	// Revoke token -> immediate 401.
	revRec := doAuthPOST(t, srv, "/api/admin/tokens/revoke", `{"id":"`+cBody.Token.ID+`"}`, ck, csrf)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", revRec.Code, revRec.Body.String())
	}
	if r := doV1(http.MethodGet, "/api/v1/versions/"+targetVer, "", tok, ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d, want 401", r.Code)
	}

	// ⑤ Audit log contains token name and ZERO token plaintext.
	logEntries, _ := filepath.Glob(filepath.Join(dataDir, "logs", "*.log"))
	var allLogs strings.Builder
	for _, lf := range logEntries {
		b, _ := os.ReadFile(lf)
		allLogs.Write(b)
	}
	if strings.Contains(allLogs.String(), tok) || strings.Contains(allLogs.String(), roBody.Plaintext) {
		t.Fatal("API token plaintext leaked to logs!")
	}
	_ = root

	// ⑥ OpenAPI 3 doc docs/api-v1.yaml MUST match every registered /api/v1/* route 1:1.
	yamlPath := filepath.Join("..", "..", "docs", "api-v1.yaml")
	yamlBytes, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatalf("read docs/api-v1.yaml: %v", err)
	}
	yamlPaths := make(map[string]bool)
	rePath := regexp.MustCompile(`(?m)^  (/api/v1/[^:\s]+):\s*$`)
	for _, m := range rePath.FindAllStringSubmatch(string(yamlBytes), -1) {
		yamlPaths[m[1]] = true
	}
	regPaths := make(map[string]bool)
	for _, e := range srv.routes {
		if strings.HasPrefix(e.Pattern, "/api/v1/") {
			regPaths[e.Pattern] = true
			if !yamlPaths[e.Pattern] {
				t.Errorf("registered route %s missing from docs/api-v1.yaml", e.Pattern)
			}
		}
	}
	for yp := range yamlPaths {
		if !regPaths[yp] {
			t.Errorf("docs/api-v1.yaml path %s is not registered in routes.go", yp)
		}
	}
}

func TestN9_14_EmptyDirInPlaceSwapAndThreeStateGuardPresent(t *testing.T) {
	jsBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(jsBytes)
	for _, tok := range []string{"VR.isBusy", "VR.tryInPlaceEmptySwap", "VR.buildDownloadCommands"} {
		if !strings.Contains(src, tok) {
			t.Fatalf("web/static/app.js missing %s helper", tok)
		}
	}
}
