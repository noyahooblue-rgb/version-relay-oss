// rc3 — rc3 复核提出的「预留会话归属校验」一项：
// touch / drop / abort 三个操作端点与续传匹配 FindResumable
// 是否只能作用于调用者自己的会话。核查结论是四处在 rc3 里
// 都已有归属校验（逐处位置见 results/v080-rc3/ownership-check.md），
// 本文件补 点名的两条钉住测试：
//
//  1. 用户 A 对用户 B 的预留会话调 touch、drop、abort 均被
//     拒绝，且 B 的预留分毫不变；A 对 B 的上传会话调
//     /api/upload/abort 同样被拒（按会话不存在处理，不泄露
//     归属），B 的上传仍在飞。
//  2. FindResumable 只匹配同一用户、同一目标：B 用与 A 完全
//     相同的（目标/大小/哈希）发无会话 init，接续不到 A 的
//     隐式会话，只能开自己的新会话、占自己的那份字节。
package web

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"testing"
)

// Pinned ownership test 1: every session-scoped operation
// refuses a non-owner, and the owner's holds are byte-for-byte
// unchanged afterwards. The reservation-level operations answer
// 403 (the space handlers' established口径: unknown session is
// 404, someone else's is 403); the upload-level abort answers
// 404 because the upload manager never leaks that another
// user's session exists.
func TestRC3ReservationOwnershipCrossUserRejected(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie1 := login(t, srv)
	csrf1 := csrfFor(t, srv, cookie1)
	cookie2, csrf2 := addSecondUploader(t, srv)

	// User 1 holds an explicit reservation (800) and an
	// in-flight session-less upload (implicit hold, 500).
	tX := versionRel + "/归属甲.bin"
	rec := post(t, srv, "/api/space/reserve",
		fmt.Sprintf(`{"files":[{"target":%q,"size":800}]}`, tX), cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("reserve = %d: %s", rec.Code, rec.Body.String())
	}
	sid := decodeJSON(t, rec)["session_id"].(string)

	rec = adHocInit(t, srv, versionRel+"/归属乙.bin", 500, cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	uploadID := decodeJSON(t, rec)["upload_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != 1300 {
		t.Fatalf("outstanding before foreign attempts = %d, want 1300", got)
	}

	// User 2 tries every operation on user 1's sessions.
	attempts := []struct {
		name string
		path string
		body string
		want int
	}{
		{"touch", "/api/space/reserve/touch",
			fmt.Sprintf(`{"session_id":%q}`, sid), http.StatusForbidden},
		{"drop", "/api/space/reserve/drop",
			fmt.Sprintf(`{"session_id":%q,"target":%q}`, sid, tX), http.StatusForbidden},
		{"reserve/abort", "/api/space/reserve/abort",
			fmt.Sprintf(`{"session_id":%q}`, sid), http.StatusForbidden},
		{"upload/abort", "/api/upload/abort",
			fmt.Sprintf(`{"upload_id":%q}`, uploadID), http.StatusNotFound},
	}
	for _, a := range attempts {
		rec = post(t, srv, a.path, a.body, cookie2, csrf2)
		if rec.Code != a.want {
			t.Fatalf("foreign %s = %d, want %d: %s", a.name, rec.Code, a.want, rec.Body.String())
		}
	}

	// Nothing moved: both holds stand, the reservation session
	// is still open, and user 1's upload is still live.
	if got := srv.space.ReservedOutstanding(); got != 1300 {
		t.Fatalf("outstanding after foreign attempts = %d, want 1300 (unchanged)", got)
	}
	if _, ok := srv.space.Get(sid); !ok {
		t.Fatal("owner's reservation session vanished after foreign attempts")
	}
	rec = post(t, srv, "/api/upload/status",
		fmt.Sprintf(`{"upload_id":%q}`, uploadID), cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner's upload status after foreign abort = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	// And the owner can still operate its own session.
	rec = post(t, srv, "/api/space/reserve/touch",
		fmt.Sprintf(`{"session_id":%q}`, sid), cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner touch after foreign attempts = %d: %s", rec.Code, rec.Body.String())
	}
}

// Pinned ownership test 2: the §4.2 resume match is scoped
// to (user, target) — a second user replaying the exact same
// target/size/hash does NOT adopt the first user's half-done
// implicit session; it opens its own upload and holds its own
// bytes. The owner's own retry still resumes, as before.
func TestRC3FindResumableScopedToOwnerAndTarget(t *testing.T) {
	srv, _, _ := newM2Server(t, "")
	cookie1 := login(t, srv)
	csrf1 := csrfFor(t, srv, cookie1)
	cookie2, csrf2 := addSecondUploader(t, srv)

	target := versionRel + "/归属续传.bin"
	// adHocInit derives the sha from 800 'a' bytes; recompute it
	// to address FindResumable with the same tuple it stored.
	sha := fmt.Sprintf("%x", sha256.Sum256(bytes800a()))

	rec := adHocInit(t, srv, target, 800, cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	up1 := decodeJSON(t, rec)["upload_id"].(string)
	if got := srv.space.ReservedOutstanding(); got != 800 {
		t.Fatalf("outstanding after owner init = %d, want 800", got)
	}

	// Manager level: the match exists for the owner only, and
	// only for the same target.
	spaceID, ok := srv.uploads.FindResumable(m2User, target, 800, sha)
	if !ok || spaceID == "" || !srv.space.IsImplicit(spaceID) {
		t.Fatalf("FindResumable(owner) = %q, %v — want the implicit hold", spaceID, ok)
	}
	if _, ok := srv.uploads.FindResumable(b1User2, target, 800, sha); ok {
		t.Fatal("FindResumable(stranger, same target) matched — cross-user resume is open")
	}
	if _, ok := srv.uploads.FindResumable(m2User, versionRel+"/别的.bin", 800, sha); ok {
		t.Fatal("FindResumable(owner, other target) matched — target is not part of the key")
	}

	// HTTP level: the stranger's identical session-less init
	// gets a NEW upload session and holds its OWN 800.
	rec = adHocInit(t, srv, target, 800, cookie2, csrf2)
	if rec.Code != http.StatusOK {
		t.Fatalf("stranger ad-hoc init = %d: %s", rec.Code, rec.Body.String())
	}
	up2 := decodeJSON(t, rec)["upload_id"].(string)
	if up2 == up1 {
		t.Fatalf("stranger resumed owner's upload session %s", up1)
	}
	if got := srv.space.ReservedOutstanding(); got != 1600 {
		t.Fatalf("outstanding after stranger init = %d, want 1600 (each holds its own)", got)
	}

	// The owner's retry still resumes the owner's session.
	rec = adHocInit(t, srv, target, 800, cookie1, csrf1)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner re-init = %d: %s", rec.Code, rec.Body.String())
	}
	if got := decodeJSON(t, rec)["upload_id"].(string); got != up1 {
		t.Fatalf("owner re-init upload_id = %s, want resumed %s", got, up1)
	}
	if got := srv.space.ReservedOutstanding(); got != 1600 {
		t.Fatalf("outstanding after owner resume = %d, want 1600 (no double hold)", got)
	}

	// Cleanup: each owner aborts its own; everything settles.
	for _, tc := range []struct {
		id     string
		cookie *http.Cookie
		csrf   string
	}{{up1, cookie1, csrf1}, {up2, cookie2, csrf2}} {
		rec = post(t, srv, "/api/upload/abort",
			fmt.Sprintf(`{"upload_id":%q}`, tc.id), tc.cookie, tc.csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("cleanup abort %s = %d: %s", tc.id, rec.Code, rec.Body.String())
		}
	}
	if got := srv.space.ReservedOutstanding(); got != 0 {
		t.Fatalf("outstanding after cleanup = %d, want 0", got)
	}
}

func bytes800a() []byte {
	b := make([]byte, 800)
	for i := range b {
		b[i] = 'a'
	}
	return b
}
