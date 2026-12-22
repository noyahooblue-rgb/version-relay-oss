package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAuditPartsUploadHTTP: the wire contract web/src/lib/transfer
// relies on — init without a hash, a digest per chunk, the lookup of
// known members, error codes, completion, and the released reservation.
func TestAuditPartsUploadHTTP(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie, csrf := loginM2(t, srv)
	post := func(url string, body []byte, sum string) *httptest.ResponseRecorder {
		t.Helper()
		hd := writeHeaders(cookie, csrf)
		if sum != "" {
			hd["X-Chunk-SHA256"] = sum
		}
		return authedReq(t, srv, url, bytes.NewReader(body), cookie, hd)
	}
	const target = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-1/app.bin"
	data := []byte(strings.Repeat("0123456789", 100))
	s := sha256.Sum256(data)
	sum := hex.EncodeToString(s[:])
	initBody := []byte(fmt.Sprintf(`{"target":%q,"size":%d,"parts":true,"modified":5}`, target, len(data)))

	rec := post("/api/upload/init", initBody, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("init = %d %s", rec.Code, rec.Body)
	}
	meta := decodeJSON(t, rec)
	id := meta["upload_id"].(string)
	if meta["parts"] != true || meta["reuse"] != true {
		t.Fatalf("init answer: %v", meta)
	}
	// Asking again continues the same session.
	if again := decodeJSON(t, post("/api/upload/init", initBody, "")); again["upload_id"] != id {
		t.Fatalf("second init opened %v", again["upload_id"])
	}
	key := make([]byte, 24)
	binary.LittleEndian.PutUint32(key, 1)
	have := decodeJSON(t, post("/api/upload/known?id="+id, key, ""))["have"].(string)
	if raw, err := base64.StdEncoding.DecodeString(have); err != nil || len(raw) != 1 || raw[0] != 0 {
		t.Fatalf("known = %q", have)
	}
	if rec := post("/api/upload/known?id="+id, key[:7], ""); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed key list = %d", rec.Code)
	}
	chunk := "/api/upload/chunk?index=0&id=" + id
	for _, c := range []struct {
		url, sum string
		status   int
		code     string
	}{
		{chunk, strings.Repeat("0", 64), http.StatusUnprocessableEntity, "chunk_mismatch"},
		{chunk + "&refs=1", sum, http.StatusBadRequest, "bad_request"},
		{chunk + "&refs=99999999", sum, http.StatusBadRequest, "bad_request"},
		{chunk, "", http.StatusBadRequest, "bad_request"},
	} {
		rec := post(c.url, data, c.sum)
		if rec.Code != c.status || decodeJSON(t, rec)["code"] != c.code {
			t.Errorf("%s: %d %s", c.url, rec.Code, rec.Body)
		}
	}
	if rec := post(chunk, data, sum); rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d %s", rec.Code, rec.Body)
	}
	if st := decodeJSON(t, post("/api/upload/status", []byte(`{"upload_id":"`+id+`"}`), "")); st["sums"] != sum {
		t.Errorf("status sums = %v", st["sums"])
	}
	list := sha256.Sum256(s[:])
	rec = post("/api/upload/complete", []byte(`{"upload_id":"`+id+`","list_sha256":"`+hex.EncodeToString(list[:])+`"}`), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body)
	}
	got, err := os.ReadFile(filepath.Join(srv.cfg.Storage.Root, filepath.FromSlash(target)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("landed: %v", err)
	}
	if n := srv.space.ReservedOutstanding(); n != 0 {
		t.Errorf("%d bytes still reserved", n)
	}

	// Switched off in the configuration.
	off := false
	srv.cfg.Upload.ReuseContent = &off
	other := []byte(strings.Replace(string(initBody), "app.bin", "b.bin", 1))
	meta = decodeJSON(t, post("/api/upload/init", other, ""))
	if meta["reuse"] != false {
		t.Errorf("reuse = %v although switched off", meta["reuse"])
	}
}

// TestAuditCompleteAskedAgain: the file landed but the browser never
// got the answer. Asking again with the same upload_id gives the first
// answer, does the bookkeeping once, and is limited to the same user,
// the same content and an hour.
func TestAuditCompleteAskedAgain(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie, csrf := loginM2(t, srv)
	const target = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-1/app.bin"
	abs := filepath.Join(srv.cfg.Storage.Root, filepath.FromSlash(target))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte("earlier"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := []byte("new content")
	s := sha256.Sum256(data)
	list := sha256.Sum256(s[:])
	hd := writeHeaders(cookie, csrf)
	post := func(url, body, sum string) *httptest.ResponseRecorder {
		h := writeHeaders(cookie, csrf)
		if sum != "" {
			h["X-Chunk-SHA256"] = sum
		}
		return authedReq(t, srv, url, strings.NewReader(body), cookie, h)
	}
	meta := decodeJSON(t, post("/api/upload/init", fmt.Sprintf(`{"target":%q,"size":%d,"parts":true,"modified":5}`, target, len(data)), ""))
	id := meta["upload_id"].(string)
	if rec := post("/api/upload/chunk?index=0&id="+id, string(data), hex.EncodeToString(s[:])); rec.Code != http.StatusOK {
		t.Fatalf("chunk = %d %s", rec.Code, rec.Body)
	}
	complete := func(list string) string {
		return fmt.Sprintf(`{"upload_id":%q,"overwrite":true,"list_sha256":%q}`, id, list)
	}
	good := complete(hex.EncodeToString(list[:]))

	// Several at once: one lands it, the others wait for its answer.
	recs := make([]*httptest.ResponseRecorder, 6)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			recs[i] = authedReq(t, srv, "/api/upload/complete", strings.NewReader(good), cookie, hd)
		}()
	}
	wg.Wait()
	first := decodeJSON(t, recs[0])
	if first["landed"] != target || first["replaced"] != true || first["trash_session"] == "" {
		t.Fatalf("first answer: %v", first)
	}
	for _, rec := range append(recs, post("/api/upload/complete", good, "")) {
		if rec.Code != http.StatusOK || !reflect.DeepEqual(decodeJSON(t, rec), first) {
			t.Errorf("asked again: %d %s", rec.Code, rec.Body)
		}
	}
	if got, _ := os.ReadFile(abs); !bytes.Equal(got, data) {
		t.Fatalf("landed %q", got)
	}
	if des, _ := os.ReadDir(srv.trashDir); len(des) != 1 {
		t.Errorf("%d entries in the trash, want the one replaced file", len(des))
	}

	if rec := post("/api/upload/complete", complete(strings.Repeat("0", 64)), ""); decodeJSON(t, rec)["code"] != "session_not_found" {
		t.Errorf("other content: %d %s", rec.Code, rec.Body)
	}
	for _, c := range []struct {
		user string
		at   time.Time
		want bool
	}{
		{"someone-else", time.Now(), false},
		{m2User, time.Now(), true},
		{m2User, time.Now().Add(2 * finishedUploadTTL), false},
	} {
		u, release := srv.finished.begin(c.user, id, c.at)
		if got := u.resp != nil; got != c.want {
			t.Errorf("%s at %v: remembered = %v", c.user, c.at, got)
		}
		release()
	}
	if n := len(srv.finished.m); n != 0 {
		t.Errorf("%d entries left", n)
	}
}
