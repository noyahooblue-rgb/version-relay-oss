package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"version-relay/internal/seal"
	"version-relay/internal/upload"
	"version-relay/internal/users"
)

// 0.9.1: a system admin deletes a version that an open unseal window
// keeps locked. Field report: during 追加解封 the page said 未封版 but an
// old version could not be deleted ("已封版，不能删除").

type winEnv struct {
	*p1aEnv
	tok        string
	v1, v2, v3 string // v1, v2 sealed then locked; v3 added inside the window
}

func newWinEnv(t *testing.T, mode string) *winEnv {
	t.Helper()
	e := newP1aEnv(t)
	w := &winEnv{p1aEnv: e, tok: e.token("demo-bot", `"ingest","read"`)}
	w.v1 = p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01"
	w.v2 = p1aLayer + "/DEMO-G-APP_V01.1Y_B10.02"
	w.v3 = p1aLayer + "/DEMO-G-APP_V01.1Y_B10.03"
	e.ingest(w.tok, w.v1, "a.jar", "DEMO-V1")
	e.ingest(w.tok, w.v2, "b.jar", "DEMO-V2")
	if _, _, err := e.srv.Seals().SealLayer(p1aLayer, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	target := ""
	if mode == seal.UnsealDelete {
		target = filepath.Base(w.v2)
	}
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, users.Operator{Login: "demo-admin"}, mode, target); err != nil {
		t.Fatal(err)
	}
	if mode == seal.UnsealAppend {
		e.ingest(w.tok, w.v3, "c.jar", "DEMO-V3")
	}
	return w
}

func (w *winEnv) abs(rel string) string {
	return filepath.Join(w.srv.cfg.Storage.Root, filepath.FromSlash(rel))
}

func (w *winEnv) onDisk(rel string) bool {
	_, err := os.Stat(w.abs(rel))
	return err == nil
}

func (w *winEnv) guard() *seal.UnsealGuard {
	w.t.Helper()
	lr := w.srv.Seals().LayerRecordOf(p1aLayer)
	if lr == nil {
		w.t.Fatal("no layer record")
	}
	return lr.Guard
}

func (w *winEnv) del(rel string) *httptest.ResponseRecorder {
	w.t.Helper()
	prep := doAuthPOST(w.t, w.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, rel), w.ck, w.csrf)
	tok, _ := decodeJSON(w.t, prep)["token"].(string)
	if tok == "" {
		w.t.Fatalf("no delete token for %s: %s", rel, prep.Body.String())
	}
	return doAuthPOST(w.t, w.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO 原因"}`, rel, tok, filepath.Base(rel)), w.ck, w.csrf)
}

func (w *winEnv) sessionOf(rel string) string {
	w.t.Helper()
	w.srv.trashIdx.mu.Lock()
	defer w.srv.trashIdx.mu.Unlock()
	last := ""
	for s, r := range w.srv.trashIdx.Items {
		if r == rel && s > last {
			last = s
		}
	}
	if last == "" {
		w.t.Fatalf("%s is not in the trash index", rel)
	}
	return last
}

func (w *winEnv) restore(session string) *httptest.ResponseRecorder {
	w.t.Helper()
	return doAuthPOST(w.t, w.srv, "/api/trash/restore", fmt.Sprintf(`{"session":%q}`, session), w.ck, w.csrf)
}

func (w *winEnv) noJournal() {
	w.t.Helper()
	if js, _ := filepath.Glob(filepath.Join(w.srv.cleanupJournalDir(), "*.json")); len(js) != 0 {
		w.t.Fatalf("journal left behind: %v", js)
	}
}

func (w *winEnv) reseal() error {
	_, _, err := w.srv.Seals().SealLayer(p1aLayer, "demo-admin")
	return err
}

func fileReadOnly(t *testing.T, p string) bool {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()&0o200 == 0
}

func TestWindowDeleteLockedVersionKeepsWindow(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	prep := doAuthPOST(t, w.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, w.v1), w.ck, w.csrf)
	pv, _ := decodeJSON(t, prep)["preview"].(map[string]any)
	if note, _ := pv["reseal_note"].(string); !strings.Contains(note, "其他旧版本继续锁定") {
		t.Fatalf("the dialog must say the window stays: %q", note)
	}
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if w.onDisk(w.v1) || !w.onDisk(w.v2) || !w.onDisk(w.v3) {
		t.Fatal("exactly the deleted version must be gone")
	}
	g := w.guard()
	if g == nil || g.Mode != seal.UnsealAppend || g.LocksFolder(filepath.Base(w.v1)) || !g.LocksFolder(filepath.Base(w.v2)) {
		t.Fatalf("window after the delete: %+v", g)
	}
	if !fileReadOnly(t, w.abs(w.v2+"/b.jar")) {
		t.Fatal("another locked version lost its read-only attribute")
	}
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal after the delete: %v", err)
	}
	lr := w.srv.Seals().LayerRecordOf(p1aLayer)
	if len(lr.Folders) != 2 || lr.HasFolder(filepath.Base(w.v1)) {
		t.Fatalf("sealed folders %+v", lr.Folders)
	}
}

// The delete must not weaken the reseal check of the other versions.
func TestWindowDeleteStillCatchesOtherChanges(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	p := w.abs(w.v2 + "/b.jar")
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("DEMO-XX"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.reseal(); !errors.Is(err, seal.ErrResealMismatch) {
		t.Fatalf("a changed locked version must stop the reseal, got %v", err)
	}
}

func TestWindowDeleteNewVersionStaysPlain(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	if rec := w.del(w.v3); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if g := w.guard(); g == nil || len(g.Dropped) != 0 || len(g.Locked) != 2 {
		t.Fatalf("deleting a new version must not touch the baseline: %+v", g)
	}
}

func TestWindowDeleteRestoreLocksAgain(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	want := w.guard().Locked
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	rec := w.restore(w.sessionOf(w.v1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"relocked":true`) {
		t.Fatalf("restore = %d %s", rec.Code, rec.Body.String())
	}
	g := w.guard()
	if len(g.Dropped) != 0 || fmt.Sprint(g.Locked) != fmt.Sprint(want) {
		t.Fatalf("baseline after restore %+v, want %+v", g, want)
	}
	if !fileReadOnly(t, w.abs(w.v1+"/a.jar")) {
		t.Fatal("restored version is not read-only")
	}
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal after restore: %v", err)
	}
}

func TestWindowRestoreRefusesChangedContent(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	sess := w.sessionOf(w.v1)
	p := filepath.Join(w.srv.trashDir, sess, filepath.FromSlash(w.v1), "a.jar")
	if err := os.WriteFile(p, []byte("DEMO-XX"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rec := w.restore(sess); rec.Code != http.StatusConflict {
		t.Fatalf("restore of changed content = %d %s", rec.Code, rec.Body.String())
	}
	if w.onDisk(w.v1) {
		t.Fatal("changed content went back into the layer")
	}
	w.noJournal()
}

// A folder uploaded under the deleted name is a new version: deleting
// and restoring it never makes it an old, locked one.
func TestWindowDeleteSameNameUploadIsNotTheOldVersion(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	old := w.sessionOf(w.v1)
	w.ingest(w.tok, w.v1, "a.jar", "DEMO-NEW")
	if rec := w.restore(old); rec.Code != http.StatusConflict {
		t.Fatalf("restore over a same-named version = %d", rec.Code)
	}
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete new = %d %s", rec.Code, rec.Body.String())
	}
	fresh := ""
	for s, r := range w.srv.trashIdx.Items {
		if r == w.v1 && s != old {
			fresh = s
		}
	}
	if rec := w.restore(fresh); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "relocked") {
		t.Fatalf("restore new = %d %s", rec.Code, rec.Body.String())
	}
	if w.guard().LocksFolder(filepath.Base(w.v1)) {
		t.Fatal("a new upload was locked as the old version")
	}
}

func TestWindowDeleteEmptyVersion(t *testing.T) {
	e := newP1aEnv(t)
	w := &winEnv{p1aEnv: e, tok: e.token("demo-bot", `"ingest","read"`), v1: p1aLayer + "/DEMO-G-APP_V01.1Y_B10.01", v2: p1aLayer + "/DEMO-G-APP_V01.1Y_B10.02"}
	e.ingest(w.tok, w.v2, "b.jar", "DEMO-V2")
	if err := os.MkdirAll(w.abs(w.v1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Seals().UnsealLayerMode(p1aLayer, e.adminOp(), seal.UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if rec := w.restore(w.sessionOf(w.v1)); rec.Code != http.StatusOK {
		t.Fatalf("restore = %d %s", rec.Code, rec.Body.String())
	}
	if g := w.guard(); len(g.LockedEmpty) != 1 || len(g.Locked) != 1 {
		t.Fatalf("an empty version must return to LockedEmpty: %+v", g)
	}
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
}

// A manual delete window: other versions can go too, and when nothing
// is left the window ends instead of leaving a layer nobody can seal.
func TestWindowDeleteInDeleteWindow(t *testing.T) {
	w := newWinEnv(t, seal.UnsealDelete)
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete non-target = %d %s", rec.Code, rec.Body.String())
	}
	if g := w.guard(); g == nil || g.Mode != seal.UnsealDelete {
		t.Fatalf("the window must stay while the target is there: %+v", g)
	}
	if rec := w.restore(w.sessionOf(w.v1)); rec.Code != http.StatusOK {
		t.Fatalf("restore in a delete window = %d %s", rec.Code, rec.Body.String())
	}
	if rec := w.del(w.v2); rec.Code != http.StatusOK { // the target
		t.Fatalf("delete target = %d %s", rec.Code, rec.Body.String())
	}
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete last = %d %s", rec.Code, rec.Body.String())
	}
	if lr := w.srv.Seals().LayerRecordOf(p1aLayer); lr.State != seal.StateUnsealed || lr.Guard != nil {
		t.Fatalf("an empty delete window must end: %+v", lr)
	}
}

func TestWindowDeleteMoveFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		abnormal bool
	}{
		"nothing moved": {errors.New("DEMO 文件被占用"), false},
		"half moved":    {fmt.Errorf("%w: DEMO", upload.ErrMoveRollbackFailed), true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWinEnv(t, seal.UnsealAppend)
			orig := moveIntoTrashSession
			moveIntoTrashSession = func(string, string, string, string) (string, error) { return "", tc.err }
			t.Cleanup(func() { moveIntoTrashSession = orig })
			if rec := w.del(w.v1); rec.Code != http.StatusInternalServerError {
				t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
			}
			if !w.onDisk(w.v1) {
				t.Fatal("version left its place")
			}
			w.noJournal()
			lr := w.srv.Seals().LayerRecordOf(p1aLayer)
			if (lr.State == seal.StateAbnormal) != tc.abnormal {
				t.Fatalf("state %s, abnormal wanted %v", lr.State, tc.abnormal)
			}
			if !tc.abnormal && (!lr.Guard.LocksFolder(filepath.Base(w.v1)) || !fileReadOnly(t, w.abs(w.v1+"/a.jar"))) {
				t.Fatal("the version must stay locked and read-only")
			}
		})
	}
}

func TestWindowDeleteRecordFailurePutsVersionBack(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	orig := dropLockedFn
	dropLockedFn = func(*seal.Store, string, string, string, users.Operator) error {
		return errors.New("DEMO 磁盘写满")
	}
	t.Cleanup(func() { dropLockedFn = orig })
	if rec := w.del(w.v1); rec.Code != http.StatusInternalServerError {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if !w.onDisk(w.v1) || !fileReadOnly(t, w.abs(w.v1+"/a.jar")) || !w.guard().LocksFolder(filepath.Base(w.v1)) {
		t.Fatal("the version must be back in place, locked")
	}
	if len(w.srv.trashIdx.Items) != 0 {
		t.Fatalf("trash index still holds %v", w.srv.trashIdx.Items)
	}
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
}

// Killed at every step of a delete: start-up finishes or undoes it and
// never seals the layer.
func TestWindowDeleteRecovery(t *testing.T) {
	for _, stage := range []string{"before move", "after move", "after booking", "after record", "half moved"} {
		t.Run(stage, func(t *testing.T) {
			w := newWinEnv(t, seal.UnsealAppend)
			folder, op := filepath.Base(w.v1), w.adminOp()
			j := &featureCleanupJournal{Kind: journalKindDelete, Window: windowDrop, Layer: p1aLayer, Folder: folder, Op: op, At: time.Now(), Size: 7}
			if err := w.srv.saveCleanupJournal(j); err != nil {
				t.Fatal(err)
			}
			w.srv.seals.SetFolderReadOnly(w.abs(w.v1), w.v1, false)
			if stage != "before move" {
				sess, _, err := w.srv.trashMoveJournaled(w.abs(w.v1), w.v1, func(s string) error {
					j.Session = s
					return w.srv.saveCleanupJournal(j)
				})
				if err != nil {
					t.Fatal(err)
				}
				if stage == "after booking" || stage == "after record" {
					w.srv.afterVersionTrashed(sess, w.v1, 7, op)
				}
				if stage == "after record" {
					if err := w.srv.seals.DropLocked(p1aLayer, folder, sess, op); err != nil {
						t.Fatal(err)
					}
				}
				if stage == "half moved" {
					if err := os.MkdirAll(w.abs(w.v1), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
			w.srv.recoverFeatureCleanups()
			w.noJournal()
			lr := w.srv.Seals().LayerRecordOf(p1aLayer)
			switch stage {
			case "before move":
				if !lr.Guard.LocksFolder(folder) || !fileReadOnly(t, w.abs(w.v1+"/a.jar")) {
					t.Fatal("the version must be locked again")
				}
			case "half moved":
				if lr.State != seal.StateAbnormal || !w.srv.trashIdx.needsReview(j.Session) {
					t.Fatalf("files on both sides must stop the layer: %+v", lr)
				}
				return
			default:
				if _, ok := lr.Guard.DroppedBySession(j.Session); !ok || lr.Guard.LocksFolder(folder) {
					t.Fatalf("baseline not finished: %+v", lr.Guard)
				}
				if _, ok := w.srv.trashIdx.lookup(j.Session); !ok {
					t.Fatal("trash item not booked")
				}
			}
			if lr.State != seal.StateUnsealed || lr.Guard == nil || lr.Guard.Mode != seal.UnsealAppend {
				t.Fatalf("recovery closed the window: %+v", lr)
			}
			if err := w.reseal(); err != nil {
				t.Fatalf("reseal after recovery: %v", err)
			}
		})
	}
}

func TestWindowRestoreRecovery(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved=%v", moved), func(t *testing.T) {
			w := newWinEnv(t, seal.UnsealAppend)
			if rec := w.del(w.v1); rec.Code != http.StatusOK {
				t.Fatalf("delete = %d", rec.Code)
			}
			sess, folder := w.sessionOf(w.v1), filepath.Base(w.v1)
			inTrash := filepath.Join(w.srv.trashDir, sess, filepath.FromSlash(w.v1))
			j := &featureCleanupJournal{Window: windowRestore, Layer: p1aLayer, Folder: folder, Session: sess, Op: w.adminOp(), Size: 7, At: time.Now()}
			if err := w.srv.saveCleanupJournal(j); err != nil {
				t.Fatal(err)
			}
			w.srv.seals.SetFolderReadOnly(inTrash, w.v1, true)
			if moved {
				if err := os.Rename(inTrash, w.abs(w.v1)); err != nil {
					t.Fatal(err)
				}
			}
			w.srv.recoverFeatureCleanups()
			w.noJournal()
			if w.guard().LocksFolder(folder) != moved || w.onDisk(w.v1) != moved {
				t.Fatalf("after recovery locked=%v on disk=%v, want both %v", w.guard().LocksFolder(folder), w.onDisk(w.v1), moved)
			}
			if moved {
				if _, ok := w.srv.trashIdx.lookup(sess); ok {
					t.Fatal("restored item still in the trash index")
				}
			} else if fileReadOnly(t, filepath.Join(inTrash, "a.jar")) {
				t.Fatal("the trash item must stay a plain, writable copy")
			}
			if err := w.reseal(); err != nil {
				t.Fatalf("reseal: %v", err)
			}
		})
	}
}

// A restore from another volume stopped after the version was back and
// before the trash gave its copy up.
func TestWindowRestoreRecoveryWithCopyInTrash(t *testing.T) {
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprintf("whole=%v", whole), func(t *testing.T) {
			w := newWinEnv(t, seal.UnsealAppend)
			if rec := w.del(w.v1); rec.Code != http.StatusOK {
				t.Fatalf("delete = %d", rec.Code)
			}
			sess, folder := w.sessionOf(w.v1), filepath.Base(w.v1)
			inTrash := filepath.Join(w.srv.trashDir, sess, filepath.FromSlash(w.v1))
			if err := os.CopyFS(w.abs(w.v1), os.DirFS(inTrash)); err != nil {
				t.Fatal(err)
			}
			if !whole {
				if err := os.WriteFile(filepath.Join(w.abs(w.v1), "a.jar"), []byte("DEMO-??"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			j := &featureCleanupJournal{Window: windowRestore, Layer: p1aLayer, Folder: folder, Session: sess, Op: w.adminOp(), Size: 7, At: time.Now()}
			if err := w.srv.saveCleanupJournal(j); err != nil {
				t.Fatal(err)
			}
			w.srv.recoverFeatureCleanups()
			_, err := os.Stat(inTrash)
			if !whole {
				if err != nil {
					t.Fatalf("the trash must keep its copy: %v", err)
				}
				if st := w.srv.Seals().LayerStatus(p1aLayer).State; st != seal.StateAbnormal {
					t.Fatalf("state = %s, want 需要处理", st)
				}
				return
			}
			w.noJournal()
			if !os.IsNotExist(err) || !w.guard().LocksFolder(folder) || !fileReadOnly(t, filepath.Join(w.abs(w.v1), "a.jar")) {
				t.Fatalf("the version must be locked again and the trash free of it: %v", err)
			}
			if err := w.reseal(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A failed record write during a restore leaves the item in the trash.
func TestWindowRestoreRecordFailure(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	if rec := w.del(w.v1); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d", rec.Code)
	}
	orig := relockFn
	relockFn = func(*seal.Store, string, string, string, users.Operator) error {
		return errors.New("DEMO 磁盘写满")
	}
	t.Cleanup(func() { relockFn = orig })
	sess := w.sessionOf(w.v1)
	if rec := w.restore(sess); rec.Code != http.StatusInternalServerError {
		t.Fatalf("restore = %d %s", rec.Code, rec.Body.String())
	}
	if w.onDisk(w.v1) {
		t.Fatal("an unlocked old version was left in the layer")
	}
	relockFn = orig
	if rec := w.restore(sess); rec.Code != http.StatusOK {
		t.Fatalf("second restore = %d %s", rec.Code, rec.Body.String())
	}
}

// Two admins delete two versions of the layer at once: each either
// succeeds or is told to wait, and the baseline matches the disk.
func TestWindowDeleteConcurrent(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	var wg sync.WaitGroup
	for _, v := range []string{w.v1, w.v2} {
		prep := doAuthPOST(t, w.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, v), w.ck, w.csrf)
		tok, _ := decodeJSON(t, prep)["token"].(string)
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := doAuthPOST(t, w.srv, "/api/delete", fmt.Sprintf(`{"path":%q,"token":%q,"confirm_name":%q,"reason":"DEMO"}`, v, tok, filepath.Base(v)), w.ck, w.csrf)
			if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
				t.Errorf("delete %s = %d %s", v, rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	g := w.guard()
	for _, v := range []string{w.v1, w.v2} {
		if g.LocksFolder(filepath.Base(v)) != w.onDisk(v) {
			t.Fatalf("%s: locked and on disk disagree", v)
		}
	}
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
}

// 清理旧功能版 works inside an append window as well.
func TestWindowFeatureCleanup(t *testing.T) {
	srv, root, _ := newM2Server(t, "")
	layer := "DEMO-PROJ/DEMO-B65/功能版本"
	old, cur := "DEMO-G-APP_V01.1Y_B65.03", "DEMO-G-APP_V01.1Y_B65.04"
	rc6Ver(t, root, layer+"/"+old, "old")
	rc6Ver(t, root, layer+"/"+cur, "cur")
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatal(err)
	}
	if err := srv.Seals().UnsealLayerMode(layer, users.Operator{Login: m2User}, seal.UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	ck, csrf := managerSessionForTest(t, srv)
	// Deleting a version stays a system-admin action in the window too.
	if rec := doAuthPOST(t, srv, "/api/delete/prepare", `{"path":"`+layer+`/`+old+`"}`, ck, csrf); rec.Code != http.StatusForbidden {
		t.Fatalf("version admin prepare = %d, want 403", rec.Code)
	}
	rec := doAuthPOST(t, srv, "/api/feature-cleanup", `{"layer":"`+layer+`","folders":["`+old+`"],"reason":"DEMO","confirm":"`+old+`"}`, ck, csrf)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("cleanup = %d %s", rec.Code, rec.Body.String())
	}
	id, _ := decodeJSON(t, rec)["task_id"].(string)
	if task := waitSealTaskDone(t, srv, id); task.State != "done" {
		t.Fatalf("task %+v", task)
	}
	lr := srv.Seals().LayerRecordOf(layer)
	if lr.Guard == nil || lr.Guard.LocksFolder(old) || !lr.Guard.LocksFolder(cur) {
		t.Fatalf("window after the cleanup: %+v", lr.Guard)
	}
	if _, _, err := srv.Seals().SealLayer(layer, m2User); err != nil {
		t.Fatalf("reseal: %v", err)
	}
}

func TestLayerStatusReportsUnsealMode(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	rec := doAuthPOST(t, w.srv, "/api/seal/layer-status", fmt.Sprintf(`{"path":%q}`, p1aLayer), w.ck, w.csrf)
	body := decodeJSON(t, rec)
	if body["state"] != seal.StateUnsealed || body["unseal_mode"] != seal.UnsealAppend {
		t.Fatalf("layer-status state %v mode %v", body["state"], body["unseal_mode"])
	}
}

// failRecord makes one of the record writes fail until
// the returned function (or the end of the test).
func failRecord(t *testing.T, fn *func(*seal.Store, string, string, string, users.Operator) error) func() {
	t.Helper()
	orig := *fn
	undo := func() { *fn = orig }
	*fn = func(*seal.Store, string, string, string, users.Operator) error {
		return errors.New("DEMO 磁盘写满")
	}
	t.Cleanup(undo)
	return undo
}

// held asserts that nothing can change the layer and that a changed old
// version can therefore not end up in a seal.
func (w *winEnv) held() {
	w.t.Helper()
	if err := w.reseal(); !errors.Is(err, seal.ErrLayerHeld) {
		w.t.Fatalf("reseal of an unfinished layer = %v", err)
	}
	for _, rel := range []string{w.v1, w.v2, w.v3, p1aLayer + "/DEMO-G-APP_V01.1Y_B10.09"} {
		if w.srv.Seals().WindowRefusal(rel) == "" || !w.srv.Seals().FrozenForPath(rel) {
			w.t.Fatalf("%s can still be written", rel)
		}
	}
	js, _ := filepath.Glob(filepath.Join(w.srv.cleanupJournalDir(), "*.json"))
	if len(js) != 1 {
		w.t.Fatalf("journals = %v", js)
	}
	before, _ := os.ReadFile(js[0])
	if rec := doAuthPOST(w.t, w.srv, "/api/delete/prepare", fmt.Sprintf(`{"path":%q}`, w.v2), w.ck, w.csrf); decodeJSON(w.t, rec)["token"] != nil {
		if rec := w.del(w.v2); rec.Code == http.StatusOK {
			w.t.Fatal("another version was deleted from an unfinished layer")
		}
	}
	if after, _ := os.ReadFile(js[0]); string(after) != string(before) {
		w.t.Fatal("the unfinished journal was overwritten")
	}
}

// Review of PR 56, P1: the kill came after the move back, and the start
// cannot write the record either. The version is in place but not in
// the baseline: the layer must stand still until it is.
func TestWindowRestoreRecoveryFailureHoldsLayer(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	w.del(w.v1)
	sess, folder := w.sessionOf(w.v1), filepath.Base(w.v1)
	j := &featureCleanupJournal{Window: windowRestore, Layer: p1aLayer, Folder: folder, Session: sess, Op: w.adminOp(), Size: 7, At: time.Now()}
	if err := w.srv.saveCleanupJournal(j); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(w.srv.trashDir, sess, filepath.FromSlash(w.v1)), w.abs(w.v1)); err != nil {
		t.Fatal(err)
	}
	works := failRecord(t, &relockFn)
	w.srv.recoverFeatureCleanups()
	works()
	w.held()
	w.srv.recoverFeatureCleanups() // the next start
	w.noJournal()
	if !w.guard().LocksFolder(folder) {
		t.Fatal("the restored version is not locked")
	}
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal after recovery: %v", err)
	}
}

// Locking comes before the move, so a failed move leaves nothing
// unlocked in the layer; when even the record cannot be put back, the
// layer is held until the next start.
func TestWindowRestoreMoveFailure(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	w.del(w.v1)
	sess, folder := w.sessionOf(w.v1), filepath.Base(w.v1)
	orig := moveOutFn
	t.Cleanup(func() { moveOutFn = orig })
	moveOutFn = func(s *Server, it trashItem, dst string) error {
		if !w.guard().LocksFolder(folder) {
			t.Error("moved before it was locked")
		}
		return errors.New("DEMO 文件被占用")
	}
	if rec := w.restore(sess); rec.Code != http.StatusInternalServerError {
		t.Fatalf("restore = %d", rec.Code)
	}
	w.noJournal()
	if w.onDisk(w.v1) || w.guard().LocksFolder(folder) {
		t.Fatal("a failed restore changed the layer")
	}
	works := failRecord(t, &dropLockedFn)
	if rec := w.restore(sess); rec.Code != http.StatusInternalServerError {
		t.Fatalf("restore = %d", rec.Code)
	}
	works()
	moveOutFn = orig
	w.held()
	if rec := w.restore(sess); rec.Code == http.StatusOK {
		t.Fatal("restored into an unfinished layer")
	}
	w.srv.recoverFeatureCleanups()
	w.noJournal()
	if rec := w.restore(sess); rec.Code != http.StatusOK {
		t.Fatalf("restore after recovery = %d %s", rec.Code, rec.Body.String())
	}
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal: %v", err)
	}
}

// Neither the delete nor 需要处理 could be recorded.
func TestWindowStuckWithoutRecordHoldsLayer(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	j := &featureCleanupJournal{Kind: journalKindDelete, Window: windowDrop, Layer: p1aLayer, Folder: filepath.Base(w.v1), Op: w.adminOp(), At: time.Now(), Size: 7}
	if _, _, err := w.srv.trashMoveJournaled(w.abs(w.v1), w.v1, func(s string) error { j.Session = s; return w.srv.saveCleanupJournal(j) }); err != nil {
		t.Fatal(err)
	}
	works := failRecord(t, &dropLockedFn)
	w.srv.recoverFeatureCleanups()
	works()
	w.held()
	w.srv.recoverFeatureCleanups()
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal after recovery: %v", err)
	}
}

// Review P2: a journal left over from a window that has ended must not
// touch the layer sealed since.
func TestWindowJournalOfEndedWindow(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	w.del(w.v1)
	j := &featureCleanupJournal{Kind: journalKindDelete, Window: windowDrop, Layer: p1aLayer, Folder: filepath.Base(w.v1), Session: w.sessionOf(w.v1), Op: w.adminOp(), At: time.Now(), Size: 7}
	if err := w.srv.saveCleanupJournal(j); err != nil {
		t.Fatal(err)
	}
	w.ingest(w.tok, w.v1, "a.jar", "DEMO-NEW")
	if err := w.reseal(); err != nil {
		t.Fatal(err)
	}
	w.srv.recoverFeatureCleanups()
	w.noJournal()
	if lr := w.srv.Seals().LayerRecordOf(p1aLayer); lr.State != seal.StateSealed {
		t.Fatalf("a properly sealed layer became %s: %s", lr.State, lr.AbnormalReason)
	}
	if !fileReadOnly(t, w.abs(w.v1+"/a.jar")) {
		t.Fatal("a sealed file lost its read-only attribute")
	}
}

// Same leftover while the window is still open: the folder in place is
// a new upload, not half a move.
func TestWindowJournalOfFinishedDelete(t *testing.T) {
	w := newWinEnv(t, seal.UnsealAppend)
	w.del(w.v1)
	j := &featureCleanupJournal{Kind: journalKindDelete, Window: windowDrop, Layer: p1aLayer, Folder: filepath.Base(w.v1), Session: w.sessionOf(w.v1), Op: w.adminOp(), At: time.Now(), Size: 7}
	if err := w.srv.saveCleanupJournal(j); err != nil {
		t.Fatal(err)
	}
	w.ingest(w.tok, w.v1, "a.jar", "DEMO-NEW")
	w.srv.recoverFeatureCleanups()
	w.noJournal()
	if err := w.reseal(); err != nil {
		t.Fatalf("reseal: %v", err)
	}
}

// Review P2: the window also ends when its target is the last to go.
func TestDeleteWindowEndsWithTargetLast(t *testing.T) {
	w := newWinEnv(t, seal.UnsealDelete)
	for _, rel := range []string{w.v1, w.v2} {
		if rec := w.del(rel); rec.Code != http.StatusOK {
			t.Fatalf("delete %s = %d %s", rel, rec.Code, rec.Body.String())
		}
	}
	if lr := w.srv.Seals().LayerRecordOf(p1aLayer); lr.State != seal.StateUnsealed || lr.Guard != nil {
		t.Fatalf("an empty delete window must end: %+v", lr)
	}
	w.ingest(w.tok, w.v3, "c.jar", "DEMO-V3")
	if err := w.reseal(); err != nil {
		t.Fatalf("seal: %v", err)
	}
}
