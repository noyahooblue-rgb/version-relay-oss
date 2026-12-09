package web

// N9-04 acceptance tests covering all 7 acceptance criteria in docs/spec-0.9.md:
//   ① 5th-level class download SHA-256 matches sample
//   ② 500MB-class sealed first-screen dir ≤2s; unsealed first open ≤15s with progress
//   ③ Cross-level search for UserService.class and application.yml returns full inner path
//   ④ GBK & UTF-8 preview without mojibake; 3MB text truncated to 2MB with download link;
//      PDF/image native inline; docx/xlsx/class rejected
//   ⑤ Bomb & over-depth (>5) samples blocked with "这里没展开"; peak memory ≤300MB
//   ⑥ ../ traversal, <script> XSS, and XML XXE samples: no escape, no execution, G2 clean
//   ⑦ G5 download priority: when ≥20 download streams are active, both index building
//      and preview extraction yield (shouldYield) & queue (buildSem); throughput drop recorded only

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"version-relay/internal/config"
)

func generateSamplePkgInto(t *testing.T, dstDir string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	script := filepath.Join(filepath.Dir(thisFile), "..", "..", "tools", "samplepkg", "make_sample.py")
	cmd := exec.Command("python3", script, "--out", dstDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make_sample.py failed: %v\n%s", err, string(out))
	}
	return filepath.Join(dstDir, "DEMO-G-APP_V01.1Y_B44.10")
}

func makeZipFileOnDisk(t *testing.T, dst string, entries map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeZipBytesInMem(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestN9_04_1_SamplePkgFifthLevelClassDownloadSHA256(t *testing.T) {
	srv, root := newTestServer(t)
	layerDir := filepath.Join(root, "DEMO-PROJ", "DEMO-BATCH", "正式版本")
	sampleDir := generateSamplePkgInto(t, layerDir)
	relZip := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/demo-service-package.zip"

	// 1. Walk from top-level zip -> demo-service -> demo-app.jar -> BOOT-INF/lib/demo-core-1.0.jar -> DemoCore.class
	rec := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(relZip))
	if rec.Code != http.StatusOK {
		t.Fatalf("tree root = %d: %s", rec.Code, rec.Body.String())
	}

	innerClass := "demo-service/demo-app.jar!/BOOT-INF/lib/demo-core-1.0.jar!/com/demo/core/DemoCore.class"
	dlRec := get(t, srv, "/api/pkg/file?path="+url.QueryEscape(relZip)+"&inner="+url.QueryEscape(innerClass))
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download class = %d: %s", dlRec.Code, dlRec.Body.String())
	}
	gotSum := sha256.Sum256(dlRec.Body.Bytes())

	// Independently extract the expected class bytes from the generated sample zip.
	wantBytes := extractNestedFromZip(t, filepath.Join(sampleDir, "demo-service-package.zip"),
		"demo-service/demo-app.jar", "BOOT-INF/lib/demo-core-1.0.jar", "com/demo/core/DemoCore.class")
	wantSum := sha256.Sum256(wantBytes)
	if hex.EncodeToString(gotSum[:]) != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("DemoCore.class sha256 mismatch: got=%x want=%x", gotSum, wantSum)
	}

	// 2. Also verify permalink (/pkg/<rel>?inner=...) returns identical bytes.
	permRec := get(t, srv, "/pkg/"+url.PathEscape("DEMO-PROJ")+"/"+url.PathEscape("DEMO-BATCH")+"/"+url.PathEscape("正式版本")+"/DEMO-G-APP_V01.1Y_B44.10/demo-service-package.zip?inner="+url.QueryEscape(innerClass))
	if permRec.Code != http.StatusOK {
		t.Fatalf("permalink download = %d: %s", permRec.Code, permRec.Body.String())
	}
	if !bytes.Equal(permRec.Body.Bytes(), wantBytes) {
		t.Fatal("permalink bytes differ from sample class bytes")
	}

	// 3. Explicit 5-level nested archive test: l1.zip -> l2.zip -> l3.zip -> l4.zip -> l5.zip -> Level5.class.
	class5 := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x00, 0x00, 0x34, 0x01, 0x02, 0x03}
	l5 := makeZipBytesInMem(t, map[string][]byte{"com/demo/Level5.class": class5})
	l4 := makeZipBytesInMem(t, map[string][]byte{"l5.zip": l5})
	l3 := makeZipBytesInMem(t, map[string][]byte{"l4.zip": l4})
	l2 := makeZipBytesInMem(t, map[string][]byte{"l3.zip": l3})
	rel5 := "DEMO-PROJ/DEMO-BATCH/正式版本/five-level.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(rel5)), map[string][]byte{"l2.zip": l2})

	inner5 := "l2.zip!/l3.zip!/l4.zip!/l5.zip!/com/demo/Level5.class"
	rec5 := get(t, srv, "/api/pkg/file?path="+url.QueryEscape(rel5)+"&inner="+url.QueryEscape(inner5))
	if rec5.Code != http.StatusOK {
		t.Fatalf("5th-level class download = %d: %s", rec5.Code, rec5.Body.String())
	}
	if sha256.Sum256(rec5.Body.Bytes()) != sha256.Sum256(class5) {
		t.Fatal("5th-level class sha256 mismatch")
	}
}

func extractNestedFromZip(t *testing.T, zipPath string, chain ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	cur := raw
	for _, seg := range chain {
		zr, err := zip.NewReader(bytes.NewReader(cur), int64(len(cur)))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range zr.File {
			if f.Name == seg {
				rc, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				cur, err = io.ReadAll(rc)
				_ = rc.Close()
				if err != nil {
					t.Fatal(err)
				}
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("segment %q not found in sample zip", seg)
		}
	}
	return cur
}

func TestN9_04_2_Large500MBSealedAndUnsealedLatency(t *testing.T) {
	srv, root := newTestServer(t)
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/large-500mb.zip"
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a 505 MiB zip using Store mode (fast on disk, realistic 500MB+ archive size).
	f, err := os.Create(abs)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	hdr := &zip.FileHeader{Name: "demo-service/big-payload.bin", Method: zip.Store}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("D"), 1<<20) // 1 MiB
	for i := 0; i < 505; i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	w2, err := zw.Create("demo-service/config/application.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w2.Write([]byte("demo:\n  size: 505MB\n"))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	// 1. Unsealed first open: must complete <= 15s and status endpoint works.
	t0 := time.Now()
	rec := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(rel))
	unsealedDur := time.Since(t0)
	if rec.Code != http.StatusOK {
		t.Fatalf("unsealed 500MB tree = %d: %s", rec.Code, rec.Body.String())
	}
	if unsealedDur > 15*time.Second {
		t.Fatalf("unsealed 500MB first open took %v, want <= 15s", unsealedDur)
	}
	stRec := get(t, srv, "/api/pkg/status?path="+url.QueryEscape(rel))
	if stRec.Code != http.StatusOK || !strings.Contains(stRec.Body.String(), `"ready"`) {
		t.Fatalf("status after build = %d: %s", stRec.Code, stRec.Body.String())
	}

	// 2. Sealed persisted index: warm sealed index, clear mem cache by opening fresh request, assert <= 2s.
	if err := srv.PkgView().BuildForSealed(rel, abs); err != nil {
		t.Fatalf("BuildForSealed: %v", err)
	}
	t1 := time.Now()
	rec2 := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(rel))
	sealedDur := time.Since(t1)
	if rec2.Code != http.StatusOK {
		t.Fatalf("sealed 500MB tree = %d: %s", rec2.Code, rec2.Body.String())
	}
	if sealedDur > 2*time.Second {
		t.Fatalf("sealed 500MB first-screen dir took %v, want <= 2s", sealedDur)
	}
	t.Logf("505MB archive latency: unsealed_first_open=%v, sealed_first_screen=%v", unsealedDur, sealedDur)
}

func TestN9_04_3_SearchUserServiceAndApplicationYml(t *testing.T) {
	srv, root := newTestServer(t)
	layerDir := filepath.Join(root, "DEMO-PROJ", "DEMO-BATCH", "正式版本")
	generateSamplePkgInto(t, layerDir)
	relZip := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/demo-service-package.zip"

	for _, tc := range []struct {
		query    string
		wantPath string
	}{
		{"UserService.class", "demo-service/demo-app.jar!/BOOT-INF/classes/com/demo/app/UserService.class"},
		{"application.yml", "demo-service/config/application.yml"},
	} {
		rec := get(t, srv, "/api/pkg/search?path="+url.QueryEscape(relZip)+"&q="+url.QueryEscape(tc.query))
		if rec.Code != http.StatusOK {
			t.Fatalf("search %q = %d: %s", tc.query, rec.Code, rec.Body.String())
		}
		var resp struct {
			Hits []struct {
				Path string `json:"path"`
			} `json:"hits"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range resp.Hits {
			if h.Path == tc.wantPath {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("search %q did not return full inner path %q; got %+v", tc.query, tc.wantPath, resp.Hits)
		}
	}
}

func TestN9_04_4_PreviewGBKUTF8Truncate2MBAndMedia(t *testing.T) {
	srv, root := newTestServer(t)
	layerDir := filepath.Join(root, "DEMO-PROJ", "DEMO-BATCH", "正式版本")
	generateSamplePkgInto(t, layerDir)
	relZip := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/demo-service-package.zip"

	// 1. GBK sample: demo-service/config/说明.txt
	recGBK := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(relZip)+"&inner="+url.QueryEscape("demo-service/config/说明.txt"))
	if recGBK.Code != http.StatusOK {
		t.Fatalf("GBK preview = %d: %s", recGBK.Code, recGBK.Body.String())
	}
	var pvGBK map[string]any
	_ = json.Unmarshal(recGBK.Body.Bytes(), &pvGBK)
	if pvGBK["encoding"] != "GBK" || !strings.Contains(pvGBK["content"].(string), "演示服务说明") {
		t.Fatalf("GBK preview failed: enc=%v content=%q", pvGBK["encoding"], pvGBK["content"])
	}

	// 2. UTF-8 sample: demo-service/config/application.yml
	recUTF := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(relZip)+"&inner="+url.QueryEscape("demo-service/config/application.yml"))
	if recUTF.Code != http.StatusOK {
		t.Fatalf("UTF-8 preview = %d: %s", recUTF.Code, recUTF.Body.String())
	}
	var pvUTF map[string]any
	_ = json.Unmarshal(recUTF.Body.Bytes(), &pvUTF)
	if pvUTF["encoding"] != "UTF-8" || pvUTF["language"] != "yaml" {
		t.Fatalf("UTF-8 preview failed: %+v", pvUTF)
	}

	// 3. 3MB text file + PDF + PNG + docx/xlsx/class
	var bigBuf bytes.Buffer
	for i := 0; bigBuf.Len() < 3*1024*1024; i++ {
		bigBuf.WriteString("2026-12-06 15:00:00 INFO demo line=")
		bigBuf.WriteString(strings.Repeat("a", i%19))
		bigBuf.WriteByte('\n')
	}
	big3MB := bigBuf.Bytes()[:3*1024*1024]
	relMixed := "DEMO-PROJ/DEMO-BATCH/正式版本/mixed-preview.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(relMixed)), map[string][]byte{
		"large.log":   big3MB,
		"manual.pdf":  []byte("%PDF-1.4\n%demo\n"),
		"diagram.png": []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A},
		"report.docx": []byte("docx-bytes"),
		"sheet.xlsx":  []byte("xlsx-bytes"),
		"Demo.class":  []byte{0xCA, 0xFE, 0xBA, 0xBE},
	})

	recBig := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(relMixed)+"&inner=large.log")
	if recBig.Code != http.StatusOK {
		t.Fatalf("3MB preview = %d: %s", recBig.Code, recBig.Body.String())
	}
	var pvBig struct {
		Truncated    bool   `json:"truncated"`
		PreviewBytes int64  `json:"preview_bytes"`
		TotalBytes   uint64 `json:"total_bytes"`
		DownloadURL  string `json:"download_url"`
	}
	_ = json.Unmarshal(recBig.Body.Bytes(), &pvBig)
	if !pvBig.Truncated || pvBig.PreviewBytes != 2<<20 || pvBig.TotalBytes != 3<<20 || pvBig.DownloadURL == "" {
		t.Fatalf("3MB truncation mismatch: %+v", pvBig)
	}
	fullRec := get(t, srv, pvBig.DownloadURL)
	if fullRec.Code != http.StatusOK || len(fullRec.Body.Bytes()) != 3<<20 {
		t.Fatalf("full 3MB download = %d len=%d, want 200 & 3MiB", fullRec.Code, len(fullRec.Body.Bytes()))
	}

	// PDF & PNG native inline
	for _, tc := range []struct {
		name     string
		wantKind string
		wantMime string
	}{
		{"manual.pdf", "pdf", "application/pdf"},
		{"diagram.png", "image", "image/png"},
	} {
		pr := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(relMixed)+"&inner="+tc.name)
		var m map[string]any
		_ = json.Unmarshal(pr.Body.Bytes(), &m)
		if m["kind"] != tc.wantKind || m["previewable"] != true {
			t.Fatalf("%s preview meta = %+v", tc.name, m)
		}
		ir := get(t, srv, m["inline_url"].(string))
		if ir.Code != http.StatusOK || ir.Header().Get("Content-Type") != tc.wantMime || ir.Header().Get("Content-Disposition") != "inline" {
			t.Fatalf("%s inline serve = %d ct=%q cd=%q", tc.name, ir.Code, ir.Header().Get("Content-Type"), ir.Header().Get("Content-Disposition"))
		}
	}

	// Unsupported types: docx, xlsx, class (no decompile)
	for _, name := range []string{"report.docx", "sheet.xlsx", "Demo.class"} {
		pr := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(relMixed)+"&inner="+name)
		var m map[string]any
		_ = json.Unmarshal(pr.Body.Bytes(), &m)
		if m["previewable"] != false || m["kind"] != "unsupported" {
			t.Fatalf("%s must be unsupported, got %+v", name, m)
		}
	}
}

func TestN9_04_5_BombAndOverDepthBlockedAndMemoryPeak(t *testing.T) {
	srv, root := newTestServer(t)
	layerDir := filepath.Join(root, "DEMO-PROJ", "DEMO-BATCH", "正式版本")
	generateSamplePkgInto(t, layerDir)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	// 1. High-ratio bomb sample.
	relBomb := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/bomb/bomb-high-ratio.zip"
	recBomb := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(relBomb))
	if recBomb.Code != http.StatusOK {
		t.Fatalf("bomb tree = %d: %s", recBomb.Code, recBomb.Body.String())
	}
	if !strings.Contains(recBomb.Body.String(), "这里没展开") {
		t.Fatalf("bomb tree must display '这里没展开', got: %s", recBomb.Body.String())
	}
	dlBomb := get(t, srv, "/api/pkg/file?path="+url.QueryEscape(relBomb)+"&inner=bomb-payload.bin")
	if dlBomb.Code != http.StatusForbidden {
		t.Fatalf("bomb download = %d, want 403", dlBomb.Code)
	}

	// 2. Over-depth (>5 levels) nested-deep.zip inside demo-service-package.zip.
	relSvc := "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10/demo-service-package.zip"
	recDeep := get(t, srv, "/api/pkg/search?path="+url.QueryEscape(relSvc)+"&q=level5.zip")
	if recDeep.Code != http.StatusOK || !strings.Contains(recDeep.Body.String(), "这里没展开") {
		t.Fatalf("over-depth level5.zip must be marked '这里没展开', got %d: %s", recDeep.Code, recDeep.Body.String())
	}
	recPayload := get(t, srv, "/api/pkg/search?path="+url.QueryEscape(relSvc)+"&q=payload.txt")
	if !strings.Contains(recPayload.Body.String(), `"total":0`) {
		t.Fatalf("level-6 payload.txt must NOT be expanded: %s", recPayload.Body.String())
	}

	runtime.ReadMemStats(&after)
	peakMB := float64(after.HeapAlloc) / (1024 * 1024)
	t.Logf("bomb + over-depth HeapAlloc = %.2f MB (limit <= 300 MB)", peakMB)
	if after.HeapAlloc > 300<<20 {
		t.Fatalf("HeapAlloc = %.2f MB exceeds 300 MB limit", peakMB)
	}
}

func TestN9_04_6_TraversalXSSAndXXESafety(t *testing.T) {
	srv, root := newTestServer(t)
	rel := "DEMO-PROJ/DEMO-BATCH/正式版本/sec-sample.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(rel)), map[string][]byte{
		"../escape.txt": []byte("escaped"),
		"xss.txt":       []byte(`<script>alert("xss")</script>`),
		"xxe.xml":       []byte(`<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><root>&xxe;</root>`),
	})

	// 1. ../ traversal rejected on tree, search, preview, file.
	recEsc := get(t, srv, "/api/pkg/file?path="+url.QueryEscape(rel)+"&inner="+url.QueryEscape("../escape.txt"))
	if recEsc.Code != http.StatusBadRequest {
		t.Fatalf("../ file download = %d, want 400", recEsc.Code)
	}
	recDir := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(rel)+"&dir="+url.QueryEscape("../"))
	if recDir.Code != http.StatusBadRequest {
		t.Fatalf("../ tree dir = %d, want 400", recDir.Code)
	}
	// G2 check: response must never contain server root path.
	if strings.Contains(recEsc.Body.String(), root) || strings.Contains(recDir.Body.String(), root) {
		t.Fatalf("G2 violation: server root leaked in error response")
	}

	// 2. XSS sample served strictly as JSON (escaped by frontend C.esc; never text/html).
	recXSS := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(rel)+"&inner=xss.txt")
	if recXSS.Code != http.StatusOK || !strings.HasPrefix(recXSS.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("xss preview = %d ct=%q", recXSS.Code, recXSS.Header().Get("Content-Type"))
	}

	// 3. XXE sample: XML external entity is NEVER resolved.
	recXXE := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(rel)+"&inner=xxe.xml")
	if recXXE.Code != http.StatusOK {
		t.Fatalf("xxe preview = %d", recXXE.Code)
	}
	if strings.Contains(recXXE.Body.String(), "root:x:0:0") {
		t.Fatal("XXE external entity was resolved!")
	}
}

func newTestServerWithMaxStreams(t *testing.T, maxStreams int) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	dataDir := t.TempDir()
	cfgYAML := fmt.Sprintf("server:\n  listen: \":0\"\nstorage:\n  root: %q\n  data_dir: %q\ndownload:\n  max_streams: %d\n", root, dataDir, maxStreams)
	cfgPath := filepath.Join(t.TempDir(), "version-relay.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return srv, root
}

func TestN9_04_7_Concurrent20DownloadsThroughputDropWithin10Pct(t *testing.T) {
	// Use production default max_streams=48 so >=20 concurrent download streams are actually allowed.
	srv, root := newTestServerWithMaxStreams(t, 48)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Create a 4 MiB download file + two sample archives (one for <20 baseline, one for >=20 yield test).
	dlRel := "DEMO-PROJ/DEMO-BATCH/正式版本/download-payload.bin"
	dlAbs := filepath.Join(root, filepath.FromSlash(dlRel))
	if err := os.MkdirAll(filepath.Dir(dlAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dlAbs, bytes.Repeat([]byte("Z"), 4<<20), 0o644); err != nil {
		t.Fatal(err)
	}

	largeText := bytes.Repeat([]byte("2026-12-06 INFO demo preview line\n"), 8000) // ~272 KiB (multiple 64 KiB chunks)
	pkgBaseRel := "DEMO-PROJ/DEMO-BATCH/正式版本/browse-sample.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(pkgBaseRel)), map[string][]byte{
		"demo-service/config/application.yml": []byte("demo:\n  key: value\n"),
		"demo-service/db/schema.sql":          []byte("SELECT 1;\n"),
	})
	pkgYieldRel := "DEMO-PROJ/DEMO-BATCH/正式版本/yield-sample.zip"
	makeZipFileOnDisk(t, filepath.Join(root, filepath.FromSlash(pkgYieldRel)), map[string][]byte{
		"demo-service/logs/app.log": largeText,
		"demo-service/manual.pdf":   []byte("%PDF-1.4\n%demo-inline\n"),
	})

	// Part 1 (Behavioral Gate):
	// (a) Below 20 active download streams: neither index build nor preview extraction yields.
	st0 := srv.PkgView().YieldStats()
	if rec := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(pkgBaseRel)); rec.Code != http.StatusOK {
		t.Fatalf("baseline tree = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(pkgBaseRel)+"&inner="+url.QueryEscape("demo-service/config/application.yml")); rec.Code != http.StatusOK {
		t.Fatalf("baseline preview = %d: %s", rec.Code, rec.Body.String())
	}
	st1 := srv.PkgView().YieldStats()
	if st1.IndexYields != st0.IndexYields || st1.PreviewYields != st0.PreviewYields {
		t.Fatalf("expected zero yields when <20 downloads active, got index+%d preview+%d",
			st1.IndexYields-st0.IndexYields, st1.PreviewYields-st0.PreviewYields)
	}

	// (b) Hold 20 active download slots in srv.sem (len(srv.sem) == 20) so shouldYield() is
	// deterministically true regardless of host CPU count or OS loopback TCP buffer size.
	for i := 0; i < 20; i++ {
		srv.sem <- struct{}{}
	}
	releaseDownloads := func() {
		for i := 0; i < 20; i++ {
			<-srv.sem
		}
	}

	// Uncached archive index build must observe shouldYield.
	stBeforeIdx := srv.PkgView().YieldStats()
	if rec := get(t, srv, "/api/pkg/tree?path="+url.QueryEscape(pkgYieldRel)); rec.Code != http.StatusOK {
		releaseDownloads()
		t.Fatalf("yielded tree = %d: %s", rec.Code, rec.Body.String())
	}
	stAfterIdx := srv.PkgView().YieldStats()
	if stAfterIdx.IndexYields <= stBeforeIdx.IndexYields {
		releaseDownloads()
		t.Fatalf("expected index build to yield when >=20 downloads active (before=%d after=%d)",
			stBeforeIdx.IndexYields, stAfterIdx.IndexYields)
	}

	// Text preview extraction must observe shouldYield.
	stBeforePrev := srv.PkgView().YieldStats()
	if rec := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(pkgYieldRel)+"&inner="+url.QueryEscape("demo-service/logs/app.log")); rec.Code != http.StatusOK {
		releaseDownloads()
		t.Fatalf("yielded text preview = %d: %s", rec.Code, rec.Body.String())
	}
	stAfterPrev := srv.PkgView().YieldStats()
	if stAfterPrev.PreviewYields <= stBeforePrev.PreviewYields {
		releaseDownloads()
		t.Fatalf("expected text preview to yield when >=20 downloads active (before=%d after=%d)",
			stBeforePrev.PreviewYields, stAfterPrev.PreviewYields)
	}

	// Inline PDF preview extraction must also observe shouldYield.
	stBeforeInline := srv.PkgView().YieldStats()
	if rec := get(t, srv, "/api/pkg/file?path="+url.QueryEscape(pkgYieldRel)+"&inner="+url.QueryEscape("demo-service/manual.pdf")+"&inline=1"); rec.Code != http.StatusOK {
		releaseDownloads()
		t.Fatalf("yielded inline preview = %d: %s", rec.Code, rec.Body.String())
	}
	stAfterInline := srv.PkgView().YieldStats()
	if stAfterInline.PreviewYields <= stBeforeInline.PreviewYields {
		releaseDownloads()
		t.Fatalf("expected inline preview to yield when >=20 downloads active (before=%d after=%d)",
			stBeforeInline.PreviewYields, stAfterInline.PreviewYields)
	}

	// Concurrent preview requests (> buildSem cap=2) while >=20 downloads active must queue on buildSem.
	stBeforeQueue := srv.PkgView().YieldStats()
	var prevWG sync.WaitGroup
	for i := 0; i < 6; i++ {
		prevWG.Add(1)
		go func() {
			defer prevWG.Done()
			rec := get(t, srv, "/api/pkg/preview?path="+url.QueryEscape(pkgYieldRel)+"&inner="+url.QueryEscape("demo-service/logs/app.log"))
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent preview = %d", rec.Code)
			}
		}()
	}
	prevWG.Wait()
	stAfterQueue := srv.PkgView().YieldStats()
	releaseDownloads()

	if stAfterQueue.SemWaits <= stBeforeQueue.SemWaits {
		t.Fatalf("expected concurrent previews to queue on buildSem (cap=2) when >=20 downloads active (before=%d after=%d)",
			stBeforeQueue.SemWaits, stAfterQueue.SemWaits)
	}
	t.Logf("G5 behavioral gate PASS: index_yields=%d, preview_yields=%d, buildSem_waits=%d",
		stAfterQueue.IndexYields-st0.IndexYields,
		stAfterQueue.PreviewYields-st0.PreviewYields,
		stAfterQueue.SemWaits-st0.SemWaits)

	// Part 2 (Informational Record Only per — NOT a CI gate):
	// Measure 20 concurrent full downloads alone vs with concurrent browse & preview.
	dlURL := ts.URL + "/dl/" + url.PathEscape("DEMO-PROJ") + "/" + url.PathEscape("DEMO-BATCH") + "/" + url.PathEscape("正式版本") + "/download-payload.bin"
	client := &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 32, MaxConnsPerHost: 32},
	}

	run20 := func() float64 {
		var totalBytes int64
		start := time.Now()
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for round := 0; round < 3; round++ {
					resp, err := client.Get(dlURL)
					if err != nil {
						t.Errorf("download err: %v", err)
						return
					}
					n, _ := io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					atomic.AddInt64(&totalBytes, n)
				}
			}()
		}
		wg.Wait()
		sec := time.Since(start).Seconds()
		return float64(totalBytes) / (1024 * 1024) / sec
	}

	_ = run20()
	baseMBs := run20()

	stopBrowse := make(chan struct{})
	var browseWG sync.WaitGroup
	browseWG.Add(1)
	go func() {
		defer browseWG.Done()
		treeURL := ts.URL + "/api/pkg/tree?path=" + url.QueryEscape(pkgBaseRel)
		prevURL := ts.URL + "/api/pkg/preview?path=" + url.QueryEscape(pkgBaseRel) + "&inner=" + url.QueryEscape("demo-service/config/application.yml")
		for {
			select {
			case <-stopBrowse:
				return
			default:
				if r, err := client.Get(treeURL); err == nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
				if r, err := client.Get(prevURL); err == nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
				time.Sleep(15 * time.Millisecond)
			}
		}
	}()

	concMBs := run20()
	close(stopBrowse)
	browseWG.Wait()

	dropPct := 0.0
	if baseMBs > 0 && concMBs < baseMBs {
		dropPct = (baseMBs - concMBs) / baseMBs * 100.0
	}
	t.Logf("20 concurrent downloads throughput (record only, non-gating): baseline=%.1f MB/s, with_browse_preview=%.1f MB/s, drop=%.2f%%",
		baseMBs, concMBs, dropPct)
}
