package web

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

	"version-relay/internal/jfrog"
)

// Overall design, phase 1 (interface A): client_ref + attempt_no on
// ingest/seal (idempotency not bound to the token, a newer attempt
// supersedes older sessions), seal folders[], GET /api/v1/status,
// folder-level status, staging cleaned at start, publish tokens must
// name their source addresses.

type p1aEnv struct {
	t       *testing.T
	srv     *Server
	dataDir string
	ck      *http.Cookie
	csrf    string
}

func newP1aEnv(t *testing.T) *p1aEnv {
	t.Helper()
	srv, _, dataDir := newM2Server(t, "")
	ck, csrf := loginAdminForTest(t, srv)
	_ = doAuthPOST(t, srv, "/api/admin/publish/config/set",
		`{"auto_publish":false,"recheck_interval_seconds":600,"recheck_max_hours":24}`, ck, csrf)
	return &p1aEnv{t: t, srv: srv, dataDir: dataDir, ck: ck, csrf: csrf}
}

func (e *p1aEnv) token(name, scopes string) string {
	e.t.Helper()
	rec := doAuthPOST(e.t, e.srv, "/api/admin/tokens/create",
		fmt.Sprintf(`{"name":%q,"scopes":[%s],"allowed_ips":["192.0.2.1"],"ttl_days":30}`, name, scopes), e.ck, e.csrf)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("create token %s = %d: %s", name, rec.Code, rec.Body.String())
	}
	var body struct {
		Plaintext string `json:"plaintext"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Plaintext
}

func (e *p1aEnv) v1(method, target, body, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = "192.0.2.1:12345"
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func p1aSHA(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func p1aIngestBody(target, clientRef string, attempt int, rel, payload string) string {
	return fmt.Sprintf(`{"target_path":%q,"client_ref":%q,"attempt_no":%d,"files":[{"rel":%q,"size":%d,"sha256":%q}]}`,
		target, clientRef, attempt, rel, len(payload), p1aSHA(payload))
}

type p1aSession struct {
	SessionID string `json:"session_id"`
	Replayed  bool   `json:"replayed"`
	ClientRef string `json:"client_ref"`
	AttemptNo int    `json:"attempt_no"`
	Code      string `json:"code"`
}

func p1aDecode(t *testing.T, rec *httptest.ResponseRecorder) p1aSession {
	t.Helper()
	var s p1aSession
	_ = json.Unmarshal(rec.Body.Bytes(), &s)
	return s
}

const p1aLayer = "DEMO-PROJ/DEMO-BATCH-P1/正式版本"

func TestP1aClientRefIdempotencyNotBoundToToken(t *testing.T) {
	e := newP1aEnv(t)
	tokA := e.token("demo-bot-a", `"ingest","read"`)
	tokB := e.token("demo-bot-b", `"ingest","read"`) // the rotated token
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_B1.01"
	body := p1aIngestBody(target, "DEMO-REL-001", 1, "app.jar", "DEMO-PAYLOAD-1")

	c1 := e.v1(http.MethodPost, "/api/v1/ingest", body, tokA)
	if c1.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", c1.Code, c1.Body.String())
	}
	s1 := p1aDecode(t, c1)
	if s1.ClientRef != "DEMO-REL-001" || s1.AttemptNo != 1 {
		t.Fatalf("response must echo client_ref/attempt_no: %s", c1.Body.String())
	}
	c2 := e.v1(http.MethodPost, "/api/v1/ingest", body, tokB)
	s2 := p1aDecode(t, c2)
	if c2.Code != http.StatusOK || !s2.Replayed || s2.SessionID != s1.SessionID {
		t.Fatalf("replay under another token must find the same session: %d %s", c2.Code, c2.Body.String())
	}
	if r := e.v1(http.MethodPut, "/api/v1/ingest/"+s1.SessionID+"/files/app.jar", "DEMO-PAYLOAD-1", tokB); r.Code != http.StatusOK {
		t.Fatalf("put under the rotated token = %d: %s", r.Code, r.Body.String())
	}
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+s1.SessionID+"/complete", "", tokB); r.Code != http.StatusOK {
		t.Fatalf("complete under the rotated token = %d: %s", r.Code, r.Body.String())
	}
}

func TestP1aNewAttemptSupersedesOld(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-bot", `"ingest","read"`)
	target := p1aLayer + "/DEMO-G-APP_V01.1Y_B2.01"
	c1 := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(target, "DEMO-REL-002", 1, "app.jar", "OLD"), tok)
	s1 := p1aDecode(t, c1)
	if c1.Code != http.StatusCreated {
		t.Fatalf("attempt 1 = %d: %s", c1.Code, c1.Body.String())
	}
	_ = e.v1(http.MethodPut, "/api/v1/ingest/"+s1.SessionID+"/files/app.jar", "OL", tok)
	stage1 := filepath.Join(e.dataDir, "apiv1-staging", s1.SessionID)
	if _, err := os.Stat(stage1); err != nil {
		t.Fatalf("attempt 1 staging must exist: %v", err)
	}

	c2 := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(target, "DEMO-REL-002", 2, "app.jar", "NEW"), tok)
	s2 := p1aDecode(t, c2)
	if c2.Code != http.StatusCreated || s2.SessionID == s1.SessionID {
		t.Fatalf("attempt 2 must open a new session: %d %s", c2.Code, c2.Body.String())
	}
	r := e.v1(http.MethodPut, "/api/v1/ingest/"+s1.SessionID+"/files/app.jar?offset=2", "D", tok)
	if r.Code != http.StatusConflict || p1aDecode(t, r).Code != "session_superseded" {
		t.Fatalf("superseded session must refuse writes with session_superseded: %d %s", r.Code, r.Body.String())
	}
	if _, err := os.Stat(stage1); !os.IsNotExist(err) {
		t.Fatalf("superseded staging must be removed: %v", err)
	}
	old := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(target, "DEMO-REL-002", 1, "app.jar", "OLD"), tok)
	if old.Code != http.StatusConflict || p1aDecode(t, old).Code != "attempt_superseded" {
		t.Fatalf("an older attempt after a newer one must be refused: %d %s", old.Code, old.Body.String())
	}
	if bad := e.v1(http.MethodPost, "/api/v1/ingest", p1aIngestBody(target, "DEMO-REL-002", 0, "app.jar", "X"), tok); bad.Code != http.StatusBadRequest {
		t.Fatalf("attempt_no must be >= 1 with client_ref: %d", bad.Code)
	}
}

func TestP1aStatusEndpoint(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-reader", `"read"`)
	if r := e.v1(http.MethodGet, "/api/v1/status", "", ""); r.Code != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", r.Code)
	}
	r := e.v1(http.MethodGet, "/api/v1/status", "", tok)
	if r.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", r.Code, r.Body.String())
	}
	var st struct {
		Version         string `json:"version"`
		APIVersion      string `json:"api_version"`
		ActiveDownloads *int   `json:"active_downloads"`
		MaxStreams      int    `json:"max_streams"`
	}
	_ = json.Unmarshal(r.Body.Bytes(), &st)
	if st.Version != "test-m2" || st.APIVersion == "" || st.ActiveDownloads == nil || *st.ActiveDownloads != 0 || st.MaxStreams != 2 {
		t.Fatalf("status body: %s", r.Body.String())
	}
}

func (e *p1aEnv) ingest(tok, target, rel, payload string) {
	e.t.Helper()
	c := e.v1(http.MethodPost, "/api/v1/ingest",
		fmt.Sprintf(`{"target_path":%q,"files":[{"rel":%q,"size":%d,"sha256":%q}]}`, target, rel, len(payload), p1aSHA(payload)), tok)
	s := p1aDecode(e.t, c)
	if c.Code != http.StatusCreated {
		e.t.Fatalf("ingest %s = %d: %s", target, c.Code, c.Body.String())
	}
	if r := e.v1(http.MethodPut, "/api/v1/ingest/"+s.SessionID+"/files/"+rel, payload, tok); r.Code != http.StatusOK {
		e.t.Fatalf("put = %d", r.Code)
	}
	if r := e.v1(http.MethodPost, "/api/v1/ingest/"+s.SessionID+"/complete", "", tok); r.Code != http.StatusOK {
		e.t.Fatalf("complete = %d: %s", r.Code, r.Body.String())
	}
}

func TestP1aSealFoldersAndFolderStatus(t *testing.T) {
	e := newP1aEnv(t)
	tok := e.token("demo-pub", `"ingest","seal","publish","read"`)
	e.ingest(tok, p1aLayer+"/DEMO-G-APP_V01.1Y_B3.01", "a.jar", "DEMO-A")
	e.ingest(tok, p1aLayer+"/DEMO-G-APP_V01.1O_B3.01", "b.jar", "DEMO-B")

	if r := e.v1(http.MethodPost, "/api/v1/seal",
		fmt.Sprintf(`{"path":%q,"folders":["DEMO-NOT-THERE"],"publish":true}`, p1aLayer), tok); r.Code != http.StatusBadRequest {
		t.Fatalf("unknown folder = %d, want 400: %s", r.Code, r.Body.String())
	}
	if r := e.v1(http.MethodPost, "/api/v1/seal",
		fmt.Sprintf(`{"path":%q,"folders":["DEMO-G-APP_V01.1Y_B3.01"],"publish":true}`, p1aLayer+"/DEMO-G-APP_V01.1Y_B3.01"), tok); r.Code != http.StatusBadRequest {
		t.Fatalf("folders[] with a 4-level path = %d, want 400", r.Code)
	}
	r := e.v1(http.MethodPost, "/api/v1/seal",
		fmt.Sprintf(`{"path":%q,"folders":["DEMO-G-APP_V01.1Y_B3.01"],"publish":true,"client_ref":"DEMO-REL-003","attempt_no":1}`, p1aLayer), tok)
	if r.Code != http.StatusAccepted {
		t.Fatalf("seal folders[] = %d: %s", r.Code, r.Body.String())
	}
	var job struct {
		PipelineID string `json:"pipeline_id"`
		ClientRef  string `json:"client_ref"`
		AttemptNo  int    `json:"attempt_no"`
	}
	_ = json.Unmarshal(r.Body.Bytes(), &job)
	if job.ClientRef != "DEMO-REL-003" || job.AttemptNo != 1 {
		t.Fatalf("job must echo client_ref/attempt_no: %s", r.Body.String())
	}
	p, ok := e.srv.jfrog.GetPipeline(job.PipelineID)
	if !ok || len(p.Folders) != 1 || p.Folders[0] != "DEMO-G-APP_V01.1Y_B3.01" {
		t.Fatalf("pipeline must carry exactly the requested folders: %+v", p)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cur, _ := e.srv.jfrog.GetPipeline(job.PipelineID); cur != nil && cur.State != jfrog.PublishStatePublishing {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	v := e.v1(http.MethodGet, "/api/v1/versions/"+p1aLayer+"/DEMO-G-APP_V01.1Y_B3.01", "", tok)
	var vs struct {
		Folder *struct {
			Name      string `json:"name"`
			StatusKey string `json:"status_key"`
		} `json:"folder"`
	}
	_ = json.Unmarshal(v.Body.Bytes(), &vs)
	if v.Code != http.StatusOK || vs.Folder == nil || vs.Folder.Name != "DEMO-G-APP_V01.1Y_B3.01" || vs.Folder.StatusKey == "" {
		t.Fatalf("4-level status must carry the folder-level status: %d %s", v.Code, v.Body.String())
	}
}

func TestP1aPipelineReuseNeedsSameFoldersAndSeal(t *testing.T) {
	sealedAt := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	// A pipeline that sealed the layer itself was created before the
	// seal, so "after the seal" is judged by when it finished.
	p := &jfrog.PublishPipeline{Folders: []string{"V2", "V1"}, CreatedAt: sealedAt.Add(-time.Minute),
		CompletedAt: sealedAt.Add(time.Minute), State: jfrog.PublishStatePublished}
	if !pipelineReusable(p, []string{"V1", "V2"}, sealedAt) {
		t.Fatal("same folder set (any order) after the seal must be reusable")
	}
	if pipelineReusable(p, []string{"V1"}, sealedAt) {
		t.Fatal("a different folder set must not return the old pipeline")
	}
	if pipelineReusable(p, []string{"V1", "V2"}, sealedAt.Add(time.Hour)) {
		t.Fatal("a pipeline from before the current seal must not be returned")
	}
	running := &jfrog.PublishPipeline{Folders: []string{"V1"}, State: jfrog.PublishStatePublishing}
	if !pipelineReusable(running, []string{"V1"}, sealedAt) {
		t.Fatal("a running pipeline for the same folders is the answer")
	}
	all := &jfrog.PublishPipeline{CompletedAt: sealedAt.Add(time.Minute), State: jfrog.PublishStatePublished}
	if !pipelineReusable(all, nil, sealedAt) {
		t.Fatal("whole-layer pipeline answers a whole-layer request")
	}
}

func TestP1aStagingCleanedAtStart(t *testing.T) {
	srv, _, dataDir := newM2Server(t, "")
	_ = srv
	stale := filepath.Join(dataDir, "apiv1-staging", "ing_deadbeef")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "x.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	n := srv.cleanAPIV1Staging()
	if n != 1 {
		t.Fatalf("cleaned %d staging dirs, want 1", n)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale staging survived: %v", err)
	}
}

func TestP1aPublishTokenMustNameSourceAddresses(t *testing.T) {
	e := newP1aEnv(t)
	rec := doAuthPOST(t, e.srv, "/api/admin/tokens/create",
		`{"name":"demo-open-pub","scopes":["seal","publish"],"ttl_days":30}`, e.ck, e.csrf)
	if rec.Code == http.StatusOK {
		t.Fatalf("a publish token without allowed_ips must be refused: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "publish") {
		t.Fatalf("refusal must name the publish scope: %s", rec.Body.String())
	}
}
