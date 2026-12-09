package web

// 0.8.2 errcode gap batch (found while packaging UI batch
// page 2): two refusal paths the frontend must tell apart had
// no code of their own.
//
//   - A failed free-space probe (space.ErrDiskUnknown) merged
//     into disk_insufficient although its handling is "retry
//     later", not the cleanup guidance of a confirmed shortage.
//     It now answers disk_unknown / 503; a confirmed shortage
//     stays disk_insufficient / 507.
//   - An upload init naming a dead reservation session answered
//     the generic bad_request / 400 envelope although
//     session_not_found was already registered. It now answers
//     session_not_found at the registry's canonical 404; the
//     display text is unchanged (the rc3 frontend recovery keys
//     on it until the UI batch branches on code).

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestV082ErrcodeGapDiskUnknownVsDiskInsufficient(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	target := versionRel + "/缺口测试.bin"
	body := fmt.Sprintf(`{"files":[{"target":%q,"size":800}]}`, target)

	// Probe failure: disk_unknown / 503, numbers still attached.
	srv.space.FreeBytes = func() (uint64, error) { return 0, errors.New("statfs down") }
	rec := post(t, srv, "/api/space/reserve", body, cookie, csrf)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("dead-probe reserve = %d, want 503: %s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON(t, rec)
	if resp["code"] != "disk_unknown" {
		t.Fatalf("dead-probe code = %v, want disk_unknown: %s", resp["code"], rec.Body.String())
	}
	if _, ok := resp["numbers"]; !ok {
		t.Fatalf("dead-probe refusal lost its numbers: %s", rec.Body.String())
	}
	if info := errorCodes["disk_unknown"]; info.Status != http.StatusServiceUnavailable {
		t.Fatalf("registry disk_unknown status = %d, want 503", info.Status)
	}

	// Confirmed shortage (probe healthy, no room): unchanged
	// disk_insufficient / 507.
	srv.space.FreeBytes = func() (uint64, error) { return 0, nil }
	rec = post(t, srv, "/api/space/reserve", body, cookie, csrf)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("no-room reserve = %d, want 507: %s", rec.Code, rec.Body.String())
	}
	if code := decodeJSON(t, rec)["code"]; code != "disk_insufficient" {
		t.Fatalf("no-room code = %v, want disk_insufficient: %s", code, rec.Body.String())
	}
}

func TestV082ErrcodeGapInitDeadSessionCode(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)

	rec := post(t, srv, "/api/upload/init",
		fmt.Sprintf(`{"target":%q,"size":10,"sha256":%q,"space_session":"deadbeefdeadbeefdeadbeef"}`,
			versionRel+"/缺口测试.bin", "00"), cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("init with dead session = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	resp := decodeJSON(t, rec)
	if resp["code"] != "session_not_found" {
		t.Fatalf("init dead-session code = %v, want session_not_found: %s", resp["code"], rec.Body.String())
	}
	if msg, _ := resp["error"].(string); msg != "预留会话不存在或已过期，请重新打开上传会话" {
		t.Fatalf("init dead-session text changed: %q", msg)
	}
}
