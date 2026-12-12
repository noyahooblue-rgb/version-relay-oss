package diffstore

// rc5 batch 3a (design-rc5-field-fixes §3.2, §2.2(5)): unchanged
// versions are not captured again, one current snapshot per version,
// build-number ordering, and the same-name re-upload baseline.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

const b3Layer = "DEMO-PROJ/DEMO-BATCH/正式版本/" // rc6: only 正式版本 compare

func b3Store(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "diff"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func b3Dir(t *testing.T, files map[string]string) string {
	t.Helper()
	d := t.TempDir()
	for name, body := range files {
		p := filepath.Join(d, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func b3Capture(t *testing.T, s *Store, ver, dir string) (*Snapshot, bool) {
	t.Helper()
	digest, err := ComputeFolderDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	snap, reused, err := s.CaptureFolderDigest(b3Layer+ver, dir, "seal", digest)
	if err != nil {
		t.Fatal(err)
	}
	return snap, reused
}

func countVersion(list []SnapshotMeta, ver string) int {
	n := 0
	for _, m := range list {
		if m.VersionName == ver {
			n++
		}
	}
	return n
}

// §3.3-1: sealing again without changes reuses the snapshot.
func TestRC5B3UnchangedVersionReused(t *testing.T) {
	s := b3Store(t)
	dir := b3Dir(t, map[string]string{"a.txt": "v1", "lib/demo-core.jar": "x"})
	first, reused := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	if reused {
		t.Fatal("first capture reported as reused")
	}
	if first.Meta.ContentDigest == "" || first.Meta.SQLVersion != SQLRulesVersion || first.Meta.SQLConfigHash == "" {
		t.Fatalf("fingerprint not recorded: %+v", first.Meta)
	}
	again, reused := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	if !reused || again.Meta.ID != first.Meta.ID {
		t.Fatalf("unchanged version captured again: reused=%v id %s vs %s", reused, again.Meta.ID, first.Meta.ID)
	}
	if n := countVersion(s.ListSnapshotsAll("", true), "DEMO-G-APP_V01.1Y_B44.01"); n != 1 {
		t.Fatalf("%d snapshots for an unchanged version, want 1", n)
	}
	// The digest is the §1.9 folder digest, so the seal record's value
	// can be passed straight through.
	if got, _ := ComputeFolderDigest(dir); got != first.Meta.ContentDigest {
		t.Fatalf("ContentDigest %s != folder digest %s", first.Meta.ContentDigest, got)
	}
}

// §3.2: a changed folder, or changed rules, means a new snapshot; the
// older one is superseded and hidden from the default list.
func TestRC5B3ChangeOrRulesMeanNewSnapshot(t *testing.T) {
	s := b3Store(t)
	dir := b3Dir(t, map[string]string{"a.txt": "v1"})
	first, _ := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("v2"), 0o644)
	second, reused := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	if reused || second.Meta.ID == first.Meta.ID {
		t.Fatal("changed content was reused")
	}
	if n := countVersion(s.ListSnapshots(""), "DEMO-G-APP_V01.1Y_B44.01"); n != 1 {
		t.Fatalf("default list shows %d snapshots of one version, want 1", n)
	}
	all := s.ListSnapshotsAll("", true)
	if n := countVersion(all, "DEMO-G-APP_V01.1Y_B44.01"); n != 2 {
		t.Fatalf("list with superseded shows %d, want 2", n)
	}
	for _, m := range all {
		if m.ID == first.Meta.ID && !m.Superseded {
			t.Fatal("older snapshot not marked superseded")
		}
		if m.ID == second.Meta.ID && m.Superseded {
			t.Fatal("current snapshot marked superseded")
		}
	}
	// §3.3-5: rule change (own-jar prefixes) -> captured again.
	cfg := s.Config()
	cfg.OwnJarPrefixes = append(cfg.OwnJarPrefixes, "demo-extra-")
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	third, reused := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	if reused || third.Meta.ID == second.Meta.ID {
		t.Fatal("rule change did not force a new snapshot")
	}
	if third.Meta.SQLConfigHash == second.Meta.SQLConfigHash {
		t.Fatal("SQLConfigHash unchanged after a rule change")
	}
}

// rc6 B1 (replaces §2.3-7 build ordering): a 功能版本 has no baseline
// at all, whatever builds exist in its batch.
func TestRC6B1FeatureHasNoBaseline(t *testing.T) {
	s := b3Store(t)
	feat := "DEMO-PROJ/DEMO-BATCH/功能版本/"
	for _, v := range []string{"DEMO-G-APP_V01.1Y_B44.9", "DEMO-G-APP_V01.1Y_B44.10"} {
		snap, err := s.CaptureFolder(feat+v, b3Dir(t, map[string]string{"a.txt": v}), "seal")
		if err != nil {
			t.Fatal(err)
		}
		if prev, ok := s.FindPreviousInChain(snap.Meta); ok {
			t.Fatalf("%s has baseline %s, want none", v, prev.VersionName)
		}
		if prev, ok := s.FindPrevFormalInBatch(snap.Meta); ok {
			t.Fatalf("%s has a same-batch baseline %s, want none", v, prev.VersionName)
		}
		if cs := s.BuildCard(snap.Meta); cs != nil {
			t.Fatalf("%s got a card %+v, want none", v, cs)
		}
	}
}

// §2.3-13 / §2.2(5): a version that was NOT deleted and is captured
// again only because the rules changed keeps the previous version as
// its baseline, never its own older snapshot.
func TestRC5B3RuleReshootKeepsVersionBaseline(t *testing.T) {
	s := b3Store(t)
	b1, _ := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", b3Dir(t, map[string]string{"a.txt": "1"}))
	d2 := b3Dir(t, map[string]string{"a.txt": "2"})
	b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.02", d2)
	cfg := s.Config()
	cfg.OwnJarPrefixes = append(cfg.OwnJarPrefixes, "demo-extra-")
	_ = s.SaveConfig(cfg)
	re, reused := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.02", d2)
	if reused {
		t.Fatal("rule change reused")
	}
	// rc6: the previous 正式版本 of the batch is the same-batch line.
	if prev, ok := s.FindPrevFormalInBatch(re.Meta); !ok || prev.ID != b1.Meta.ID {
		t.Fatalf("baseline after a rule reshoot = %s, want B44.01", prev.VersionName)
	}
}

// §2.3-3: B44.01 deleted and uploaded again with different content is
// compared with its own earlier upload when no other version exists;
// with identical content (rule reshoot) there is no baseline.
func TestRC5B3SameNameReuploadBaseline(t *testing.T) {
	s := b3Store(t)
	dir := b3Dir(t, map[string]string{"a.txt": "old"})
	old, _ := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("new"), 0o644)
	cur, _ := b3Capture(t, s, "DEMO-G-APP_V01.1Y_B44.01", dir)
	prev, ok := s.FindPreviousInChain(cur.Meta)
	if !ok || prev.ID != old.Meta.ID || prev.VersionRel != cur.Meta.VersionRel {
		t.Fatalf("same-name re-upload baseline = %+v ok=%v, want the earlier B44.01", prev.ID, ok)
	}

	s2 := b3Store(t)
	d := b3Dir(t, map[string]string{"a.txt": "same"})
	b3Capture(t, s2, "DEMO-G-APP_V01.1Y_B44.01", d)
	cfg := s2.Config()
	cfg.OwnJarPrefixes = append(cfg.OwnJarPrefixes, "demo-extra-")
	_ = s2.SaveConfig(cfg)
	re, _ := b3Capture(t, s2, "DEMO-G-APP_V01.1Y_B44.01", d)
	if p, ok := s2.FindPreviousInChain(re.Meta); ok {
		t.Fatalf("identical content got its own older snapshot %s as baseline", p.ID)
	}
}

// §3.3-3: an upgraded install with duplicate snapshots per version is
// merged once at start: newest stays current, the rest superseded,
// files kept, and the count is reported for the audit log.
func TestRC5B3OneTimeMergeOfDuplicates(t *testing.T) {
	dataDir := t.TempDir()
	diffDir := filepath.Join(dataDir, "diff")
	legacy, err := openStore(diffDir, nil, nil, openOpts{legacyJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	dir := b3Dir(t, map[string]string{"a.txt": "v"})
	var ids []string
	for i := 0; i < 3; i++ { // rc4 captured again on every seal
		snap, err := legacy.CaptureFolder(b3Layer+"DEMO-G-APP_V01.1Y_B44.01", dir, "seal")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, snap.Meta.ID)
	}
	// Strip the rc5 fields as an rc4 state.json would not have them.
	raw, _ := os.ReadFile(filepath.Join(diffDir, "state.json"))
	var st map[string]any
	_ = json.Unmarshal(raw, &st)
	for _, m := range st["snapshots"].([]any) {
		mm := m.(map[string]any)
		for _, k := range []string{"superseded", "content_digest", "sql_version", "sql_config_hash"} {
			delete(mm, k)
		}
	}
	raw, _ = json.Marshal(st)
	_ = os.WriteFile(filepath.Join(diffDir, "state.json"), raw, 0o644)

	s, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.WaitReconcile()
	cur := s.ListSnapshots("")
	if len(cur) != 1 || cur[0].ID != ids[2] {
		t.Fatalf("current after merge = %+v, want only the newest %s", cur, ids[2])
	}
	if n := s.TakeSupersededByMerge(); n != 2 {
		t.Fatalf("merge reported %d superseded, want 2", n)
	}
	for _, id := range ids {
		if _, err := os.Stat(s.snapshotPath(id)); err != nil {
			t.Fatalf("snapshot file %s removed by the merge: %v", id, err)
		}
	}
	// Idempotent: a second start merges nothing.
	s.Close()
	s2, err := Open(diffDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.WaitReconcile()
	if n := s2.TakeSupersededByMerge(); n != 0 {
		t.Fatalf("second start merged %d again", n)
	}
}
