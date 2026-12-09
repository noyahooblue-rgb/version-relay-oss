package filemeta

import (
	"path/filepath"
	"testing"
	"time"

	"version-relay/internal/users"
)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "filemeta.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var opZhang = users.Operator{UserID: "u123", Login: "demo-user-a", Name: "DEMO-USER-A", IP: "198.18.0.1"}

func TestRecordGetAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filemeta.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rel := "DEMO-演示项目/B001/正式版本/V1.0/安装包.zip"
	if err := s.Record(rel, opZhang, 123, time.Unix(1700000000, 0), time.Now()); err != nil {
		t.Fatal(err)
	}
	e, ok := s.Get(rel)
	if !ok || e.Display() != "DEMO-USER-A" || e.UserID != "u123" || e.IP != "198.18.0.1" {
		t.Fatalf("entry = %+v, %v", e, ok)
	}
	// §13.9 item 7: a file with no entry (Explorer-copied) reports
	// not-found — the UI renders "—".
	if _, ok := s.Get("DEMO-演示项目/B001/正式版本/V1.0/手工拷入.txt"); ok {
		t.Fatal("unrecorded file has an entry")
	}
	// Survives a reopen.
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Get(rel); !ok {
		t.Fatal("entry lost after reopen")
	}
}

func TestTrashFollowRules(t *testing.T) {
	s := openTemp(t)
	rel := "批次A/正式版本/V2.0/a.bin"
	_ = s.Record(rel, opZhang, 123, time.Unix(1700000000, 0), time.Now())
	_ = s.Record(rel+"/", opZhang, 0, time.Time{}, time.Now()) // not a real key; folder prefix test below
	folder := "批次A/正式版本/V2.0"
	_ = s.Record(folder+"/b.bin", opZhang, 0, time.Time{}, time.Now())

	// Delete → trash: entries follow under the trash/ prefix.
	if err := s.ToTrash("sess1", rel); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(rel); ok {
		t.Fatal("entry still at live key after ToTrash")
	}
	if _, ok := s.Get(TrashKey("sess1", rel)); !ok {
		t.Fatal("entry missing under trash/ after ToTrash")
	}
	// Restore moves it back.
	if err := s.FromTrash("sess1", rel); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(rel); !ok {
		t.Fatal("entry not restored")
	}
	// Folder delete drops/moves children too.
	if err := s.ToTrash("sess2", folder); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(TrashKey("sess2", folder+"/b.bin")); !ok {
		t.Fatal("child entry did not follow the folder into trash")
	}
	// Purge forgets for good.
	if err := s.DropTrash("sess2", folder); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(TrashKey("sess2", folder+"/b.bin")); ok {
		t.Fatal("purged entry still present")
	}
}

// S5 (plan-0.8.0 §11 M3): keys are normalized by Windows rules —
// a lookup under a different case or normalization form still
// finds the entry.
func TestKeyNormalizationCaseAndNFC(t *testing.T) {
	s := openTemp(t)
	rel := "B001/正式版本/V1.0/App.EXE"
	if err := s.Record(rel, opZhang, 10, time.Unix(1700000000, 0), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get("b001/正式版本/v1.0/app.exe"); !ok {
		t.Fatal("case-variant lookup missed the entry")
	}
	// NFD (decomposed) vs NFC: "é" as e+combining acute vs single rune.
	nfd := "B001/正式版本/V1.0/café.txt"
	nfc := "B001/正式版本/V1.0/café.txt"
	if err := s.Record(nfd, opZhang, 10, time.Unix(1700000000, 0), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Get(nfc); !ok {
		t.Fatal("NFC lookup missed the NFD-recorded entry")
	}
}

// S5: display recognition double-checks size + mtime; a same-named
// replacement file does not inherit the uploader.
func TestLookupDoubleCheck(t *testing.T) {
	s := openTemp(t)
	rel := "B001/正式版本/V1.0/a.bin"
	mod := time.Unix(1700000000, 500)
	if err := s.Record(rel, opZhang, 100, mod, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Lookup(rel, 100, mod); !ok {
		t.Fatal("matching size+mod not recognized")
	}
	if _, ok := s.Lookup(rel, 101, mod); ok {
		t.Fatal("size mismatch still recognized")
	}
	if _, ok := s.Lookup(rel, 100, mod.Add(time.Second)); ok {
		t.Fatal("mtime mismatch still recognized")
	}
	// Legacy entry (no stamps) is accepted unverified.
	legacy := "B001/正式版本/V1.0/old.bin"
	_ = s.Record(legacy, opZhang, 0, time.Time{}, time.Now())
	if _, ok := s.Lookup(legacy, 999, time.Now()); !ok {
		t.Fatal("legacy entry should be accepted unverified")
	}
}

// S5: deleting the same path twice — the two trash copies' entries
// live under different session keys and never overwrite each other.
func TestTrashSessionsDoNotCollide(t *testing.T) {
	s := openTemp(t)
	rel := "B001/正式版本/V1.0/a.bin"
	_ = s.Record(rel, opZhang, 1, time.Unix(1700000000, 0), time.Now())
	if err := s.ToTrash("20260101-000000-del", rel); err != nil {
		t.Fatal(err)
	}
	_ = s.Record(rel, opZhang, 2, time.Unix(1700000100, 0), time.Now())
	if err := s.ToTrash("20260102-000000-del", rel); err != nil {
		t.Fatal(err)
	}
	e1, ok1 := s.Get(TrashKey("20260101-000000-del", rel))
	e2, ok2 := s.Get(TrashKey("20260102-000000-del", rel))
	if !ok1 || !ok2 || e1.Size != 1 || e2.Size != 2 {
		t.Fatalf("trash entries collided: %v/%v %+v %+v", ok1, ok2, e1, e2)
	}
}

// S5 (batch atomicity): a folder prefix migration persists ALL of
// its keys in the one save — reopening the store from disk shows
// the complete migrated state, never a half-migrated one.
func TestMoveFolderPersistsAllKeysAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filemeta.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	folder := "B001/正式版本/V1.0"
	for _, name := range []string{"a.bin", "b.bin", "sub/c.bin"} {
		if err := s.Record(folder+"/"+name, opZhang, 10, time.Unix(1700000000, 0), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ToTrash("sessX", folder); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.bin", "b.bin", "sub/c.bin"} {
		if _, ok := s2.Get(TrashKey("sessX", folder+"/"+name)); !ok {
			t.Fatalf("reopened store lost %s under the trash prefix", name)
		}
		if _, ok := s2.Get(folder + "/" + name); ok {
			t.Fatalf("reopened store still has %s at the live key", name)
		}
	}
}

// S5 (orphan cleanup): PruneMissing drops exactly the entries the
// keep predicate rejects — live orphans and physically-removed
// trash items — and persists the prune.
func TestPruneMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filemeta.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	live := "B001/正式版本/V1.0/exists.bin"
	orphan := "B001/正式版本/V1.0/gone.bin"
	_ = s.Record(live, opZhang, 1, time.Unix(1700000000, 0), time.Now())
	_ = s.Record(orphan, opZhang, 1, time.Unix(1700000000, 0), time.Now())
	_ = s.ToTrash("sessKeep", live)   // placeholder, moved back below
	_ = s.FromTrash("sessKeep", live) // live entry restored
	_ = s.Record(orphan, opZhang, 1, time.Unix(1700000100, 0), time.Now())
	_ = s.ToTrash("sessGone", orphan) // trash entry whose item will vanish

	keep := map[string]bool{
		FoldKey(live): true,
		// sessGone's item was physically removed: its key is absent.
	}
	n, err := s.PruneMissing(func(k string) bool { return keep[k] })
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned = %d, want 1 (only the vanished trash entry)", n)
	}
	if _, ok := s.Get(live); !ok {
		t.Fatal("live entry pruned by mistake")
	}
	if _, ok := s.Get(TrashKey("sessGone", orphan)); ok {
		t.Fatal("orphan trash entry survived the prune")
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Len() != s.Len() {
		t.Fatalf("prune not persisted: reopened len %d vs %d", s2.Len(), s.Len())
	}
}
