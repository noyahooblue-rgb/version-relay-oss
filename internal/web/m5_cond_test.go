package web

// M5 post-review closeout conditions (C6): the trash
// restore used to leave the session's empty path scaffolding
// behind, and the trash list then resurfaced it — via the
// structural-descent fallback, the index record already being
// forgotten — as a phantom 0-byte folder item that could even
// be "restored" into an empty directory at the original path.
// The fix removes the whole session folder on restore and makes
// findTrashItem refuse unindexed, unarchived, file-less trees.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"version-relay/internal/filemeta"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

func trashListSessions(t *testing.T, srv *Server, cookie *http.Cookie, csrf string) []trashItem {
	t.Helper()
	rec := adminCall(t, srv, "/api/trash/list", `{}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []trashItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Items
}

func loginM2(t *testing.T, srv *Server) (*http.Cookie, string) {
	t.Helper()
	rec := loginFrom(t, srv, m2User, m2Pass, testClientIP)
	if rec.Code != http.StatusFound {
		t.Fatalf("login = %d: %s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			return c, csrfFor(t, srv, c)
		}
	}
	t.Fatal("login carried no session cookie")
	return nil, ""
}

// Full flow: delete a file inside a version folder, restore it
// via the undo path, and the trash must be EMPTY afterwards —
// no phantom folder item, no session folder left on disk.
func TestM5C6RestoreLeavesNoPhantom(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	rel := versionRel + "/说明.txt"
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("fixture file missing: %v", err)
	}
	rec := adminCall(t, srv, "/api/fs/delete", `{"path":"`+rel+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	var del struct {
		TrashSession string `json:"trash_session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &del); err != nil {
		t.Fatal(err)
	}
	if del.TrashSession == "" {
		t.Fatal("delete response carries no trash_session")
	}
	items := trashListSessions(t, srv, cookie, csrf)
	if len(items) != 1 || items[0].Session != del.TrashSession || items[0].Kind != "file" {
		t.Fatalf("trash after delete = %+v", items)
	}
	rec = adminCall(t, srv, "/api/trash/restore", `{"session":"`+del.TrashSession+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("restored file missing at origin: %v", err)
	}
	if items := trashListSessions(t, srv, cookie, csrf); len(items) != 0 {
		t.Fatalf("trash after restore not empty (phantom residue?): %+v", items)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "trash", del.TrashSession)); !os.IsNotExist(err) {
		t.Fatalf("session folder still on disk after restore (err=%v)", err)
	}
}

// A hand-built scaffolding-only session (nested empty dirs, no
// index record, no archive entry) is neither listed nor
// restorable, and a restore attempt must not create an empty
// directory at the original path.
func TestM5C6ScaffoldingResidueNotListedNorRestorable(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	ghostRel := batchDir + "/正式版本/V9.9.9-ghost"
	session := "20260101-120000-del"
	scaf := filepath.Join(dataDir, "trash", session, filepath.FromSlash(ghostRel))
	if err := os.MkdirAll(scaf, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, it := range trashListSessions(t, srv, cookie, csrf) {
		if it.Session == session {
			t.Fatalf("scaffolding residue listed as a trash item: %+v", it)
		}
	}
	rec := adminCall(t, srv, "/api/trash/restore", `{"session":"`+session+`"}`, cookie, csrf)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("restore of residue = %d, want 404: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(ghostRel))); !os.IsNotExist(err) {
		t.Fatalf("restore attempt created an empty dir at the origin (err=%v)", err)
	}
	// The retention cleanup still removes the residue physically:
	// it works on session folders by name age, index or not.
	if n := upload.CleanupTrash(filepath.Join(dataDir, "trash"), 7, time.Now()); n < 1 {
		t.Fatalf("retention cleanup removed %d sessions, want >= 1", n)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "trash", session)); !os.IsNotExist(err) {
		t.Fatalf("residue session still on disk after cleanup (err=%v)", err)
	}
}

// The residue guard must not misfire on a legitimately deleted
// EMPTY folder: it carries an index record, stays listed at
// 0 bytes, and restores normally.
func TestM5C6IndexedEmptyFolderStillRestorable(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	rel := versionRel + "/空夹"
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := adminCall(t, srv, "/api/fs/delete", `{"path":"`+rel+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete empty folder = %d: %s", rec.Code, rec.Body.String())
	}
	var del struct {
		TrashSession string `json:"trash_session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &del); err != nil {
		t.Fatal(err)
	}
	items := trashListSessions(t, srv, cookie, csrf)
	if len(items) != 1 || items[0].Session != del.TrashSession || !items[0].IsDir || items[0].Size != 0 {
		t.Fatalf("indexed empty folder not listed as a 0-byte dir item: %+v", items)
	}
	rec = adminCall(t, srv, "/api/trash/restore", `{"session":"`+del.TrashSession+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore empty folder = %d: %s", rec.Code, rec.Body.String())
	}
	if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil || !st.IsDir() {
		t.Fatalf("empty folder not back at origin: %v", err)
	}
	if items := trashListSessions(t, srv, cookie, csrf); len(items) != 0 {
		t.Fatalf("trash after restore not empty: %+v", items)
	}
	if !strings.HasPrefix(del.TrashSession, "2") {
		t.Fatalf("unexpected session name %q", del.TrashSession)
	}
}

// Fault injection (M5 incremental confirmation, C6
// follow-up): a restore that fails midway must leave the item,
// the session folder and the index entry untouched, and the
// same item must restore successfully once the blocker is gone.
// The failure is injected by replacing the destination's parent
// directory with a regular file, so the restore's MkdirAll of
// the parent chain fails after every pre-check has passed.
func TestM5C6RestoreFailureKeepsItemAndIndex(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	rel := versionRel + "/说明.txt"
	rec := adminCall(t, srv, "/api/fs/delete", `{"path":"`+rel+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	var del struct {
		TrashSession string `json:"trash_session"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &del); err != nil {
		t.Fatal(err)
	}
	// Inject the failure: the version folder at the origin is
	// now a regular file, so restoring into it cannot proceed.
	verAbs := filepath.Join(root, filepath.FromSlash(versionRel))
	if err := os.RemoveAll(verAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(verAbs, []byte("blocker"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = adminCall(t, srv, "/api/trash/restore", `{"session":"`+del.TrashSession+`"}`, cookie, csrf)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("sabotaged restore = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	// Nothing was deleted: the trashed file is still in the
	// session folder, the index still maps the session, and the
	// item is still listed.
	trashed := filepath.Join(dataDir, "trash", del.TrashSession, filepath.FromSlash(rel))
	if _, err := os.Stat(trashed); err != nil {
		t.Fatalf("failed restore lost the trashed file: %v", err)
	}
	if got, ok := srv.trashIdx.lookup(del.TrashSession); !ok || got != rel {
		t.Fatalf("index after failed restore = %q, %v; want %q, true", got, ok, rel)
	}
	items := trashListSessions(t, srv, cookie, csrf)
	if len(items) != 1 || items[0].Session != del.TrashSession {
		t.Fatalf("trash after failed restore = %+v", items)
	}
	// Remove the blocker: the very same item restores cleanly.
	if err := os.Remove(verAbs); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(verAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	rec = adminCall(t, srv, "/api/trash/restore", `{"session":"`+del.TrashSession+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry restore = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
		t.Fatalf("retried restore did not land the file: %v", err)
	}
	if items := trashListSessions(t, srv, cookie, csrf); len(items) != 0 {
		t.Fatalf("trash after retry restore = %+v", items)
	}
}

// Legacy collided session (pre-uniqueness naming): two item
// trees share one session folder and the index — overwritten by
// the second record — names only one of them. Restoring the
// indexed item must NOT remove the folder: the sibling tree is
// an item that was never restored. Afterwards the sibling
// surfaces through the structural fallback and restores too,
// and only then is the session folder removed.
func TestM5C6CollidedSessionRestoreKeepsSibling(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	session := "20260102-030405-del"
	relA := batchDir + "/正式版本/V8.0.0A"
	relB := batchDir + "/正式版本/V8.0.0B"
	for rel, content := range map[string]string{relA: "alpha", relB: "beta"} {
		p := filepath.Join(dataDir, "trash", session, filepath.FromSlash(rel), "f.txt")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The second delete overwrote the index record: only B is
	// indexed, exactly as the old same-second collision left it.
	srv.trashIdx.record(session, relB, users.Operator{})
	rec := adminCall(t, srv, "/api/trash/restore", `{"session":"`+session+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore indexed item = %d: %s", rec.Code, rec.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relB), "f.txt")); err != nil || string(got) != "beta" {
		t.Fatalf("indexed item not restored: %q, %v", got, err)
	}
	// The sibling tree must still be in the trash folder —
	// RemoveAll here would have destroyed an un-restored item.
	sib := filepath.Join(dataDir, "trash", session, filepath.FromSlash(relA), "f.txt")
	if got, err := os.ReadFile(sib); err != nil || string(got) != "alpha" {
		t.Fatalf("sibling tree harmed by the restore: %q, %v", got, err)
	}
	// With the index entry forgotten, the sibling surfaces via
	// the structural fallback (which descends to the single
	// leaf: the item is the sibling's file) and is restorable.
	items := trashListSessions(t, srv, cookie, csrf)
	found := false
	for _, it := range items {
		if it.Session == session && it.Rel == relA+"/f.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("sibling not listed after indexed restore: %+v", items)
	}
	rec = adminCall(t, srv, "/api/trash/restore", `{"session":"`+session+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore sibling = %d: %s", rec.Code, rec.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relA), "f.txt")); err != nil || string(got) != "alpha" {
		t.Fatalf("sibling not restored: %q, %v", got, err)
	}
	// Nothing but empty scaffolding remains now: the session
	// folder is removed, as in the normal single-item flow.
	if _, err := os.Stat(filepath.Join(dataDir, "trash", session)); !os.IsNotExist(err) {
		t.Fatalf("session folder still on disk after both restores (err=%v)", err)
	}
}

// rc1-prep alignment check (M5 closeout suggestion 1):
// two deletes inside one second produce a base session and a
// suffixed one ("<ts>-del", "<ts>-del-2"). Every record that
// names the trash location must agree on the suffixed name:
// the filemeta trash keys, the trash index / listing (with the
// audit lines pairing each delete to its own path), and the
// retention cleanup's name parsing.
func TestM5C6SameSecondDeletesAlignAcrossRecords(t *testing.T) {
	srv, root, dataDir := newM2Server(t, "")
	promoteTestAdmin(t, srv) // P1c-3a: delete/restore entries are admin-only
	cookie, csrf := loginM2(t, srv)
	trashDir := filepath.Join(dataDir, "trash")

	type delPair struct{ rel, session string }
	var pairs []delPair
	// Delete in a tight loop until a same-second pair (base +
	// suffixed session sharing the 15-char timestamp prefix)
	// shows up; in-process calls take milliseconds, so a few
	// files always span at most a second boundary or two.
	for i := 0; i < 12; i++ {
		rel := versionRel + "/align-" + string(rune('a'+i)) + ".txt"
		if rec := uploadOneViaHTTP(t, srv, cookie, csrf, rel, []byte("align")); rec.Code != http.StatusOK {
			t.Fatalf("upload %s = %d: %s", rel, rec.Code, rec.Body.String())
		}
		rec := adminCall(t, srv, "/api/fs/delete", `{"path":"`+rel+`"}`, cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("delete %s = %d: %s", rel, rec.Code, rec.Body.String())
		}
		var del struct {
			TrashSession string `json:"trash_session"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &del); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, delPair{rel, del.TrashSession})
	}
	var base, suffixed delPair
	for i := 0; i < len(pairs) && suffixed.session == ""; i++ {
		for j := i + 1; j < len(pairs); j++ {
			if pairs[i].session[:15] == pairs[j].session[:15] &&
				strings.HasPrefix(pairs[j].session, pairs[i].session+"-") {
				base, suffixed = pairs[i], pairs[j]
				break
			}
		}
	}
	if suffixed.session == "" {
		t.Fatalf("no same-second suffixed session among %v", pairs)
	}

	// ① filemeta: each item's entry sits under its OWN session's
	// trash key, the origin keys are gone, and neither session's
	// key holds the other item (no cross-contamination).
	for _, p := range []delPair{base, suffixed} {
		if _, ok := srv.filemeta.Get(filemeta.TrashKey(p.session, p.rel)); !ok {
			t.Fatalf("filemeta has no entry under trash key of session %q for %q", p.session, p.rel)
		}
		if _, ok := srv.filemeta.Get(p.rel); ok {
			t.Fatalf("filemeta origin entry for %q survived its delete", p.rel)
		}
	}
	if _, ok := srv.filemeta.Get(filemeta.TrashKey(base.session, suffixed.rel)); ok {
		t.Fatal("filemeta cross-contamination: suffixed item recorded under the base session")
	}
	if _, ok := srv.filemeta.Get(filemeta.TrashKey(suffixed.session, base.rel)); ok {
		t.Fatal("filemeta cross-contamination: base item recorded under the suffixed session")
	}

	// ② Index/listing: both sessions listed, each mapped to its
	// own original path. Audit: one 删除文件 line per path (the
	// log pairs each delete with its own path; the session name
	// itself is the index's record, asserted above).
	items := trashListSessions(t, srv, cookie, csrf)
	bySession := map[string]string{}
	for _, it := range items {
		bySession[it.Session] = it.Rel
	}
	if bySession[base.session] != base.rel || bySession[suffixed.session] != suffixed.rel {
		t.Fatalf("trash listing misaligns sessions: %v (want %q→%q, %q→%q)",
			bySession, base.session, base.rel, suffixed.session, suffixed.rel)
	}
	logs, _ := filepath.Glob(filepath.Join(dataDir, "logs", "audit-*.log"))
	if len(logs) == 0 {
		t.Fatal("no audit log written")
	}
	var auditText string
	for _, lg := range logs {
		b, err := os.ReadFile(lg)
		if err != nil {
			t.Fatal(err)
		}
		auditText += string(b)
	}
	for _, p := range []delPair{base, suffixed} {
		found := false
		for _, line := range strings.Split(auditText, "\n") {
			if strings.Contains(line, "删除文件") && strings.Contains(line, p.rel) {
				found = true
			}
		}
		if !found {
			t.Fatalf("audit log has no 删除文件 line for %q:\n%s", p.rel, auditText)
		}
	}

	// The suffixed item restores through its own session name:
	// file back at the origin, filemeta entry back at the origin
	// key, session folder gone — the base session untouched.
	rec := adminCall(t, srv, "/api/trash/restore", `{"session":"`+suffixed.session+`"}`, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore suffixed = %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(suffixed.rel))); err != nil {
		t.Fatalf("suffixed item not restored to origin: %v", err)
	}
	if _, ok := srv.filemeta.Get(suffixed.rel); !ok {
		t.Fatal("filemeta entry did not return to the origin key on restore")
	}
	if _, err := os.Stat(filepath.Join(trashDir, suffixed.session)); !os.IsNotExist(err) {
		t.Fatalf("suffixed session folder still on disk after restore (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(trashDir, base.session)); err != nil {
		t.Fatalf("base session disturbed by the suffixed restore: %v", err)
	}

	// ③ Retention cleanup parses the REAL base session name the
	// API produced (15-char prefix + "-del"): aged past the
	// retention window it is physically removed.
	if n := upload.CleanupTrash(trashDir, 7, time.Now().Add(30*24*time.Hour)); n < 1 {
		t.Fatalf("retention cleanup removed %d sessions, want >= 1", n)
	}
	if _, err := os.Stat(filepath.Join(trashDir, base.session)); !os.IsNotExist(err) {
		t.Fatalf("base session survived retention cleanup (err=%v)", err)
	}
}
