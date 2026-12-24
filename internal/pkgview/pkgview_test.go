package pkgview

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func makeTestZip(t *testing.T, entries map[string][]byte) []byte {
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

func TestNestedDepthLimitAndBombAndTraversal(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewManager(filepath.Join(dir, "idx"), Options{TempDir: filepath.Join(dir, "tmp")})
	if err != nil {
		t.Fatal(err)
	}

	// Build 6-level nested zip: l1.zip -> l2.zip -> l3.zip -> l4.zip -> l5.zip -> l6.zip -> secret.txt
	// Plus a level-5 class file so we verify level 5 IS accessible and level 6 IS blocked.
	classPayload := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x00, 0x00, 0x34}
	l6 := makeTestZip(t, map[string][]byte{"secret.txt": []byte("too deep")})
	l5 := makeTestZip(t, map[string][]byte{
		"com/demo/DeepClass.class": classPayload,
		"l6.zip":                   l6,
	})
	l4 := makeTestZip(t, map[string][]byte{"l5.zip": l5})
	l3 := makeTestZip(t, map[string][]byte{"l4.zip": l4})
	l2 := makeTestZip(t, map[string][]byte{"l3.zip": l3})

	// GBK text & traversal entry & script text & 3MB text.
	gbkBytes, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("演示中文GBK编码无乱码"))
	if err != nil {
		t.Fatal(err)
	}
	var bigBuf bytes.Buffer
	for i := 0; bigBuf.Len() < 3*1024*1024; i++ {
		bigBuf.WriteString("2026-12-06 15:00:00 INFO demo-service line=")
		bigBuf.WriteString(strings.Repeat("x", i%17))
		bigBuf.WriteByte(byte('0' + (i % 10)))
		bigBuf.WriteByte('\n')
	}
	bigText := bigBuf.Bytes()[:3*1024*1024]

	outer := makeTestZip(t, map[string][]byte{
		"l2.zip":                 l2,
		"config/说明.txt":          gbkBytes,
		"config/application.yml": []byte("demo:\n  name: demo-app\n"),
		"big.log":                bigText,
		"../escape.txt":          []byte("should be ignored"),
		"xss.txt":                []byte(`<script>alert(1)</script>`),
		"doc.docx":               []byte("not previewable"),
		"bomb.bin":               bytes.Repeat([]byte{0}, 16*1024*1024),
	})
	zipPath := filepath.Join(dir, "outer.zip")
	if err := os.WriteFile(zipPath, outer, 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := mgr.GetOrBuild(context.Background(), Client{Key: "demo"}, "outer.zip", zipPath, true)
	if err != nil {
		t.Fatalf("GetOrBuild: %v", err)
	}

	// 1. Level-5 class must be indexed and downloadable with exact SHA-256.
	hits := Search(idx, "DeepClass.class", 10)
	if len(hits) != 1 {
		t.Fatalf("Search DeepClass.class = %d hits, want 1", len(hits))
	}
	rc, ent, err := mgr.OpenEntry(context.Background(), Request{DiskPath: zipPath, Inner: hits[0].Path})
	if err != nil {
		t.Fatalf("OpenEntry level-5 class: %v", err)
	}
	gotBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	wantSum := sha256.Sum256(classPayload)
	gotSum := sha256.Sum256(gotBytes)
	if hex.EncodeToString(gotSum[:]) != hex.EncodeToString(wantSum[:]) || ent.Depth != 5 {
		t.Fatalf("level-5 class mismatch: depth=%d got=%x want=%x", ent.Depth, gotSum, wantSum)
	}

	// 2. Level-6 archive must be marked NotExpanded ("这里没展开").
	l6Hits := Search(idx, "l6.zip", 10)
	if len(l6Hits) != 1 || !l6Hits[0].NotExpanded || !strings.Contains(l6Hits[0].NotExpandedReason, "这里没展开") {
		t.Fatalf("expected l6.zip to be marked NotExpanded, got %+v", l6Hits)
	}
	if secretHits := Search(idx, "secret.txt", 10); len(secretHits) != 0 {
		t.Fatalf("level-6 secret.txt must not be expanded/indexed, got %+v", secretHits)
	}

	// 3. Bomb entry must be blocked and refuse OpenEntry.
	bombHits := Search(idx, "bomb.bin", 10)
	if len(bombHits) != 1 || !bombHits[0].Blocked || !strings.Contains(bombHits[0].NotExpandedReason, "这里没展开") {
		t.Fatalf("expected bomb.bin to be blocked, got %+v", bombHits)
	}
	if _, _, err := mgr.OpenEntry(context.Background(), Request{DiskPath: zipPath, Inner: "bomb.bin"}); err == nil {
		t.Fatal("expected OpenEntry on bomb.bin to fail")
	}

	// 4. Traversal entry must not be indexed and OpenEntry must reject ../.
	if escHits := Search(idx, "escape.txt", 10); len(escHits) != 0 {
		t.Fatalf("../escape.txt must not be indexed, got %+v", escHits)
	}
	if _, _, err := mgr.OpenEntry(context.Background(), Request{DiskPath: zipPath, Inner: "../escape.txt"}); err == nil {
		t.Fatal("expected OpenEntry with ../ to be rejected")
	}

	// 5. GBK preview must decode cleanly without mojibake.
	pv, _, err := mgr.PreviewEntry(context.Background(), Request{DiskPath: zipPath, Inner: "config/说明.txt"})
	if err != nil {
		t.Fatalf("PreviewEntry GBK: %v", err)
	}
	if pv.Encoding != "GBK" || !strings.Contains(pv.Content, "演示中文GBK编码无乱码") {
		t.Fatalf("GBK preview mismatch: enc=%q content=%q", pv.Encoding, pv.Content)
	}

	// 6. 3MB text must truncate to 2MB.
	pvBig, _, err := mgr.PreviewEntry(context.Background(), Request{DiskPath: zipPath, Inner: "big.log"})
	if err != nil {
		t.Fatalf("PreviewEntry big.log: %v", err)
	}
	if !pvBig.Truncated || pvBig.PreviewBytes != MaxPreviewBytes || pvBig.TotalBytes != 3*1024*1024 {
		t.Fatalf("3MB preview truncation wrong: %+v", pvBig)
	}

	// 7. docx must be unsupported.
	pvDocx, _, err := mgr.PreviewEntry(context.Background(), Request{DiskPath: zipPath, Inner: "doc.docx"})
	if err != nil {
		t.Fatalf("PreviewEntry doc.docx: %v", err)
	}
	if pvDocx.Previewable || pvDocx.Kind != "unsupported" {
		t.Fatalf("docx must not be previewable: %+v", pvDocx)
	}
}
