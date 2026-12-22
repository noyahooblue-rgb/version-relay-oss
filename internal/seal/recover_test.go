package seal

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"version-relay/internal/users"
)

var sysAdmin = users.Operator{Login: "root"}

func sealedStore(t *testing.T) (*Store, string, *LayerRecord) {
	t.Helper()
	ss, root := newLayerStore(t)
	t.Cleanup(ss.Close)
	seedLayer(t, root)
	if _, _, err := ss.SealLayer(testLayer, "alice"); err != nil {
		t.Fatal(err)
	}
	rec, err := ss.loadLayerRecord(testLayer)
	if err != nil || rec == nil {
		t.Fatalf("record: %v %v", rec, err)
	}
	return ss, root, rec
}

var damages = map[string]func(b []byte) []byte{
	"zeroed":    func(b []byte) []byte { return make([]byte, len(b)) },
	"truncated": func(b []byte) []byte { return b[:len(b)/2] },
	"empty":     func(b []byte) []byte { return []byte{} },
	"missing":   func(b []byte) []byte { return nil },
	"still valid JSON": func(b []byte) []byte {
		return bytes.Replace(b, []byte(`"state": "sealed"`), []byte(`"state": "unsealed"`), 1)
	},
}

func damage(t *testing.T, path string, f func([]byte) []byte) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if nb := f(b); nb == nil {
		err = os.Remove(path)
	} else {
		err = os.WriteFile(path, nb, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func assertSameSeal(t *testing.T, ss *Store, want *LayerRecord) {
	t.Helper()
	ss.LayerFrozen(testLayer) // the first read notices the damage
	ss.WaitRecovery()
	got, err := ss.loadLayerRecord(testLayer)
	if err != nil || got == nil {
		t.Fatalf("record after recovery: %v %v", got, err)
	}
	if !got.SealedAt.Equal(want.SealedAt) {
		t.Errorf("sealed at %v, want %v", got.SealedAt, want.SealedAt)
	}
	a, b := *want, *got
	b.SealedAt = a.SealedAt
	if !reflect.DeepEqual(a, b) {
		t.Errorf("recovered record differs:\n got %+v\nwant %+v", b, a)
	}
	if info := ss.LayerStatus(testLayer); info.State != StateSealed || info.ManifestStale || info.ManifestTampered {
		t.Errorf("status after recovery: %+v", info)
	}
}

// TestAuditA1DamagedRecordStaysFrozen: a damaged record used to answer
// "never sealed". Whatever else is lost with it, the layer must refuse
// writes at once, and come back by itself when its files are unchanged.
func TestAuditA1DamagedRecordStaysFrozen(t *testing.T) {
	for name, f := range damages {
		for _, noBackup := range []bool{false, true} {
			if noBackup && name == "still valid JSON" {
				continue
			}
			t.Run(name+map[bool]string{true: " without backup"}[noBackup], func(t *testing.T) {
				ss, _, want := sealedStore(t)
				if noBackup { // a layer sealed by an older version
					if err := os.Remove(ss.backupPath(testLayer)); err != nil {
						t.Fatal(err)
					}
				}
				damage(t, ss.recordPath(testLayer), f)
				if !ss.LayerFrozen(testLayer) || !ss.IsSealed(testVersion) {
					t.Fatal("layer accepts writes after its record was damaged")
				}
				assertSameSeal(t, ss, want)
				evs, _ := ss.History(testLayer)
				if last := evs[len(evs)-1]; last.Action != actionRecovered {
					t.Errorf("last history line = %q", last.Action)
				}
			})
		}
	}
}

// TestAuditA1ManifestRebuilt: the manifest file is lost as well; the
// digest in the backup or the history still proves the contents.
func TestAuditA1ManifestRebuilt(t *testing.T) {
	ss, root, want := sealedStore(t)
	man := filepath.Join(root, filepath.FromSlash(testLayer), "SHA256SUMS.txt")
	body, _ := os.ReadFile(man)
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	damage(t, man, damages["zeroed"])
	assertSameSeal(t, ss, want)
	if got, _ := os.ReadFile(man); !bytes.Equal(got, body) {
		t.Error("manifest not restored")
	}
}

// TestAuditA1ChangedFileIsNamed: contents changed, so nothing thaws by
// itself; the reason names the file; the administrator's way out works.
func TestAuditA1ChangedFileIsNamed(t *testing.T) {
	for _, manifestToo := range []bool{false, true} {
		ss, root, _ := sealedStore(t)
		damage(t, ss.recordPath(testLayer), damages["zeroed"])
		if manifestToo {
			damage(t, filepath.Join(root, filepath.FromSlash(testLayer), "SHA256SUMS.txt"), damages["zeroed"])
		}
		writeFile(t, root, testVersion+"/app.bin", "ZZZZ")
		if !ss.LayerFrozen(testLayer) {
			t.Fatal("not frozen")
		}
		ss.WaitRecovery()
		info := ss.LayerStatus(testLayer)
		if info.State != StateAbnormal || !strings.Contains(info.StaleReason, "V1.2.0A/app.bin") {
			t.Fatalf("state %s reason %q", info.State, info.StaleReason)
		}
		if _, _, err := ss.SealLayer(testLayer, "root"); !errors.Is(err, ErrSealAbnormal) {
			t.Fatalf("seal on abnormal: %v", err)
		}
		// Putting the right file back and verifying is enough …
		writeFile(t, root, testVersion+"/app.bin", "AAAA")
		if d, err := ss.VerifyLayer(testLayer); err != nil || !d.OK {
			t.Fatalf("verify after repair: %+v %v", d, err)
		}
		if st := ss.LayerStatus(testLayer).State; st != StateSealed {
			t.Fatalf("state after repair = %s", st)
		}
	}
}

// TestAuditA1Unrecoverable: neither backup nor history. Locked, with a
// reason, and clear → seal works (it used to fail on the same file).
func TestAuditA1Unrecoverable(t *testing.T) {
	ss, _, _ := sealedStore(t)
	for _, p := range []string{ss.backupPath(testLayer), ss.historyPath(testLayer)} {
		damage(t, p, damages["zeroed"])
	}
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	info := ss.LayerStatus(testLayer)
	if !info.Frozen || info.State != StateAbnormal || info.StaleReason != reasonLostRecord {
		t.Fatalf("status %+v", info)
	}
	if err := ss.ClearAbnormalBy(testLayer, sysAdmin, "核对过"); err != nil {
		t.Fatal(err)
	}
	if ss.LayerFrozen(testLayer) {
		t.Fatal("still frozen after clear")
	}
	if _, _, err := ss.SealLayer(testLayer, "root"); err != nil {
		t.Fatal(err)
	}
}

// TestAuditA1UnsealWindow: a record damaged inside an unseal window must
// not open the locked versions. The backup restores the window; without
// it the layer waits for the administrator.
func TestAuditA1UnsealWindow(t *testing.T) {
	ss, _, _ := sealedStore(t)
	if err := ss.UnsealLayerMode(testLayer, sysAdmin, UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	if ss.WindowRefusal(testVersion) == "" {
		t.Error("locked version is writable after the window record was damaged")
	}
	if ss.FrozenForPath(testLayer + "/V9.9.9A") {
		t.Error("the restored window refuses a new version")
	}
	damage(t, ss.backupPath(testLayer), damages["zeroed"])
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	if !ss.LayerFrozen(testLayer) || !ss.FrozenForPath(testVersion) {
		t.Error("without a backup the layer must be locked")
	}
}

// TestAuditA1StaleBackup: an older program version, which writes no
// backup, resealed the layer; its history line wins over the backup.
func TestAuditA1StaleBackup(t *testing.T) {
	ss, root, _ := sealedStore(t)
	stale, _ := os.ReadFile(ss.backupPath(testLayer))
	if err := ss.UnsealLayerMode(testLayer, sysAdmin, UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	window, _ := os.ReadFile(ss.backupPath(testLayer))
	writeFile(t, root, testLayer+"/V1.2.0D/x.bin", "NEW!")
	if _, _, err := ss.SealLayer(testLayer, "bob"); err != nil {
		t.Fatal(err)
	}
	want, _ := ss.loadLayerRecord(testLayer)
	for _, b := range [][]byte{stale, window} {
		if err := os.WriteFile(ss.backupPath(testLayer), b, 0o644); err != nil {
			t.Fatal(err)
		}
		damage(t, ss.recordPath(testLayer), damages["zeroed"])
		if !ss.LayerFrozen(testLayer) {
			t.Fatal("not frozen")
		}
		assertSameSeal(t, ss, want)
	}
}

// blockWrite makes every write of path fail (its temp name is taken by
// a directory that is not empty) until the returned func is called.
func blockWrite(t *testing.T, path string) func() {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path+".tmp", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(path + ".tmp"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAuditA1FailedSaveKeepsBackup: an unseal that could not be stored
// is refused, so the backup must not say the window is open.
func TestAuditA1FailedSaveKeepsBackup(t *testing.T) {
	ss, _, want := sealedStore(t)
	unblock := blockWrite(t, ss.recordPath(testLayer))
	if err := ss.UnsealLayerMode(testLayer, sysAdmin, UnsealAppend, ""); err == nil {
		t.Fatal("unseal reported success without a stored record")
	}
	unblock()
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	if !ss.LayerFrozen(testLayer) {
		t.Fatal("the refused unseal opened the layer")
	}
	assertSameSeal(t, ss, want)
}

// TestAuditA1BackupAheadAtStart: power lost between the two writes. The
// record is whole, so the start makes the backup follow it.
func TestAuditA1BackupAheadAtStart(t *testing.T) {
	ss, _, want := sealedStore(t)
	sealed, _ := os.ReadFile(ss.recordPath(testLayer))
	if err := ss.UnsealLayerMode(testLayer, sysAdmin, UnsealAppend, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ss.recordPath(testLayer), sealed, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.ReconcileStartup(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(ss.backupPath(testLayer)); !bytes.Equal(got, sealed) {
		t.Fatal("the backup still differs from the record")
	}
	// The interrupted unseal never reached the history.
	evs, _ := os.ReadFile(ss.historyPath(testLayer))
	lines := bytes.SplitAfter(bytes.TrimSpace(evs), []byte("\n"))
	if err := os.WriteFile(ss.historyPath(testLayer), bytes.Join(lines[:len(lines)-1], nil), 0o644); err != nil {
		t.Fatal(err)
	}
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	if !ss.LayerFrozen(testLayer) {
		t.Fatal("not frozen")
	}
	assertSameSeal(t, ss, want)
}

// TestAuditA1OneDamagedCopy: while the repaired record cannot be stored,
// every read tries again; the damaged text is kept once.
func TestAuditA1OneDamagedCopy(t *testing.T) {
	ss, _, want := sealedStore(t)
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	unblock := blockWrite(t, ss.recordPath(testLayer))
	for range 3 {
		if !ss.LayerFrozen(testLayer) {
			t.Fatal("not frozen")
		}
		time.Sleep(1100 * time.Millisecond) // the copies used to be named by the second
	}
	kept, _ := filepath.Glob(ss.recordPath(testLayer) + damagedSuffix + "*")
	if len(kept) != 1 {
		t.Errorf("%d copies of the same damaged record", len(kept))
	}
	unblock()
	assertSameSeal(t, ss, want)
}

// TestAuditA1NotLost: layers that are open on purpose stay open.
func TestAuditA1NotLost(t *testing.T) {
	ss, _, _ := sealedStore(t)
	if ss.LayerFrozen(testLayerB) {
		t.Error("a never sealed layer is frozen")
	}
	if err := ss.VoidLayer(testLayer, sysAdmin, "deleted"); err != nil {
		t.Fatal(err)
	}
	if ss.LayerFrozen(testLayer) {
		t.Error("a voided layer is frozen")
	}
}

// TestAuditA1UnreadableIsFrozen: a file that is there but cannot be read
// (held by another program) freezes the layer without rewriting it.
func TestAuditA1UnreadableIsFrozen(t *testing.T) {
	ss, _, want := sealedStore(t)
	readRecordFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	frozen, info := ss.LayerFrozen(testLayer), ss.LayerStatus(testLayer)
	readRecordFile = os.ReadFile
	if !frozen || info.State != StateAbnormal || info.Record == nil {
		t.Errorf("frozen %v status %+v", frozen, info)
	}
	assertSameSeal(t, ss, want)
}

// TestAuditA1Startup: a damaged record is found and repaired at start,
// an interrupted check is taken up again, and records of an older
// version get a backup.
func TestAuditA1Startup(t *testing.T) {
	ss, _, want := sealedStore(t)
	if err := os.Remove(ss.backupPath(testLayer)); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.ReconcileStartup(); err != nil {
		t.Fatal(err)
	}
	if ss.readBackup(testLayer) == nil {
		t.Fatal("no backup written at start")
	}
	damage(t, ss.recordPath(testLayer), damages["zeroed"])
	if _, err := ss.ReconcileStartup(); err != nil {
		t.Fatal(err)
	}
	assertSameSeal(t, ss, want)
	half := *want
	half.State, half.Recovering, half.AbnormalReason = StateAbnormal, true, reasonRecovering
	if err := ss.saveLayerRecord(&half); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.ReconcileStartup(); err != nil {
		t.Fatal(err)
	}
	assertSameSeal(t, ss, want)
}

// TestAuditA1OlderVersionReadsRecord: the record stays plain JSON with
// the old fields, so going back to rc7 needs no conversion.
func TestAuditA1OlderVersionReadsRecord(t *testing.T) {
	ss, _, want := sealedStore(t)
	raw, _ := os.ReadFile(ss.recordPath(testLayer))
	var old struct {
		Format int    `json:"format"`
		State  string `json:"state"`
		Man    string `json:"manifest_sha256"`
	}
	if err := json.Unmarshal(raw, &old); err != nil || old.Format != manifestFmtV2 || old.State != StateSealed || old.Man != want.ManifestSHA256 {
		t.Fatalf("%+v %v", old, err)
	}
}

// TestAuditChecksReadWhileSaved: the page polls the comparison values
// while the background job stores them. On Windows a file that is just
// being renamed into place refuses to be opened; that must not surface
// as "cannot determine" (windows-ci, 2026-12-22).
func TestAuditChecksReadWhileSaved(t *testing.T) {
	ss, _, rec := sealedStore(t)
	doc, err := ss.LayerChecks(testLayer)
	if err != nil || doc == nil {
		t.Fatalf("checks: %v %v", doc, err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	reads, failed := 0, 0
	var first error
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			reads++
			if _, err := ss.LayerChecks(testLayer); err != nil {
				if failed++; first == nil {
					first = err
				}
			}
		}
	}()
	for range 300 {
		// A save that loses against the reader is retried or kept in
		// memory by its callers; only the reads are judged here.
		_ = ss.SaveLayerChecks(testLayer, rec.ManifestSHA256, doc.Entries)
	}
	close(stop)
	<-done
	if failed > 0 {
		t.Errorf("%d of %d reads failed, first: %v", failed, reads, first)
	}
}
