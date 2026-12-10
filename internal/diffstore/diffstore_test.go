package diffstore

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func generateSampleDirs(t *testing.T) (oldDir, newDir, expectedMD string) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	repoRoot := filepath.Join(filepath.Dir(thisFile), "..", "..")
	script := filepath.Join(repoRoot, "tools", "samplepkg", "make_sample.py")
	expectedMD = filepath.Join(repoRoot, "tools", "samplepkg", "expected-diff.md")
	outDir := t.TempDir()
	cmd := exec.Command("python3", script, "--out", outDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("make_sample.py failed: %v\n%s", err, string(out))
	}
	return filepath.Join(outDir, "DEMO-G-APP_V01.1Y_B44.10"),
		filepath.Join(outDir, "DEMO-G-APP_V01.1Y_B44.01"),
		expectedMD
}

func parseExpectedDiffMD(t *testing.T, mdPath string) (added, deleted, modified []string) {
	t.Helper()
	raw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatal(err)
	}
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "## ") {
			switch {
			case strings.Contains(line, "新增"):
				section = "added"
			case strings.Contains(line, "删除"):
				section = "deleted"
			case strings.Contains(line, "修改"):
				section = "modified"
			default:
				section = ""
			}
			continue
		}
		if section != "" && strings.HasPrefix(line, "- `") {
			end := strings.Index(line[3:], "`")
			if end > 0 {
				item := line[3 : 3+end]
				switch section {
				case "added":
					added = append(added, item)
				case "deleted":
					deleted = append(deleted, item)
				case "modified":
					modified = append(modified, item)
				}
			}
		}
	}
	sort.Strings(added)
	sort.Strings(deleted)
	sort.Strings(modified)
	return added, deleted, modified
}

func TestSampleB44ToB4401MatchesExpectedDiffAndSQL(t *testing.T) {
	oldDir, newDir, mdPath := generateSampleDirs(t)
	expAdded, expDeleted, expModified := parseExpectedDiffMD(t, mdPath)

	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup

	snapOld, err := st.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10", oldDir, "seal")
	if err != nil {
		t.Fatalf("capture old: %v", err)
	}
	snapNew, err := st.CaptureFolder("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01", newDir, "seal")
	if err != nil {
		t.Fatalf("capture new: %v", err)
	}

	t.Logf("adjacent snapshot delta bytes: B44.10=%d B, B44.01=%d B (limit <= 20MB)",
		snapOld.Meta.DeltaBytes, snapNew.Meta.DeltaBytes)
	if snapNew.Meta.DeltaBytes > 20<<20 {
		t.Fatalf("adjacent snapshot delta %d exceeds 20MB", snapNew.Meta.DeltaBytes)
	}

	rep, err := st.Compare(snapOld.Meta.ID, snapNew.Meta.ID, "chain")
	if err != nil {
		t.Fatalf("compare: %v", err)
	}

	gotAdded := make([]string, len(rep.Added))
	for i, f := range rep.Added {
		gotAdded[i] = f.Path
	}
	gotDeleted := make([]string, len(rep.Deleted))
	for i, f := range rep.Deleted {
		gotDeleted[i] = f.Path
	}
	gotModified := make([]string, len(rep.Modified))
	for i, f := range rep.Modified {
		gotModified[i] = f.Path
	}

	if !reflect.DeepEqual(gotAdded, expAdded) {
		t.Fatalf("added mismatch:\ngot = %v\nwant= %v", gotAdded, expAdded)
	}
	if !reflect.DeepEqual(gotDeleted, expDeleted) {
		t.Fatalf("deleted mismatch:\ngot = %v\nwant= %v", gotDeleted, expDeleted)
	}
	if !reflect.DeepEqual(gotModified, expModified) {
		t.Fatalf("modified mismatch:\ngot = %v\nwant= %v", gotModified, expModified)
	}

	// Verify third-party jars are listed separately.
	if len(rep.ThirdPartyJars) != 2 {
		t.Fatalf("expected 2 third-party jar changes (2.1 deleted, 2.2 added), got %+v", rep.ThirdPartyJars)
	}

	// Verify all 3 SQL sources (sql_file, mapper_xml, class_const) are captured.
	seenSources := map[string]bool{}
	seenTypes := map[string]bool{}
	for _, sc := range rep.SQLChanges {
		seenSources[sc.SourceKind] = true
		seenTypes[sc.ChangeType] = true
		t.Logf("SQL [%s] (%s) %s | before=%q | after=%q", sc.ChangeType, sc.SourceKind, sc.Location, sc.Before, sc.After)
	}
	for _, wantSrc := range []string{SQLSourceFile, SQLSourceMapperXML, SQLSourceClass} {
		if !seenSources[wantSrc] {
			t.Fatalf("missing SQL source %q in report; got %+v", wantSrc, rep.SQLChanges)
		}
	}
	for _, wantTyp := range []string{"added", "modified", "deleted"} {
		if !seenTypes[wantTyp] {
			t.Fatalf("missing SQL change type %q in report; got %+v", wantTyp, rep.SQLChanges)
		}
	}
}

func TestSQLNormalizationIgnoresWhitespaceAndCase(t *testing.T) {
	oldSQL := ExtractFromSQLFile("demo/upgrade.sql", []byte("  select   id, name\n  from  demo_user\n  where status = 'A' ; "))
	newSQL := ExtractFromSQLFile("demo/upgrade.sql", []byte("SELECT id, name FROM demo_user WHERE status = 'A';"))
	if changes := DiffSQL(oldSQL, newSQL); len(changes) != 0 {
		t.Fatalf("expected 0 SQL changes for whitespace/case-only edit, got %+v", changes)
	}

	oldXML := ExtractFromMapperXML("mapper/UserMapper.xml", []byte(`<mapper><select id="q1">  select id from demo_user  </select></mapper>`))
	newXML := ExtractFromMapperXML("mapper/UserMapper.xml", []byte(`<mapper><select id="q1">SELECT id
		FROM DEMO_USER</select></mapper>`))
	if changes := DiffSQL(oldXML, newXML); len(changes) != 0 {
		t.Fatalf("expected 0 XML SQL changes for whitespace/case-only edit, got %+v", changes)
	}
}

func TestRetentionProtectsProductionAndAlerts(t *testing.T) {
	st, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Windows: vr.db must be closed before TempDir cleanup
	// Make 3 distinct baseline zips of ~450 KiB each (incompressible-ish via distinct content).
	makeZip := func(tag string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		// Random-like deterministic text so gzipped blob is ~300 KiB.
		var txt bytes.Buffer
		for i := 0; i < 12000; i++ {
			txt.WriteString(tag)
			txt.WriteString("-")
			txt.WriteString(string(rune('A' + (i*17)%26)))
			txt.WriteString(string(rune('0' + (i*31)%10)))
			txt.WriteString("\n")
		}
		w, _ := zw.Create("notes.txt")
		_, _ = w.Write(txt.Bytes())
		_ = zw.Close()
		return buf.Bytes()
	}

	s1, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01", makeZip("S1"))
	if err != nil {
		t.Fatal(err)
	}
	// Mark s1 as "已上生产"
	if _, err := st.SetProduction(s1.Meta.ID, true, "admin"); err != nil {
		t.Fatal(err)
	}
	s2, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.02", makeZip("S2"))
	if err != nil {
		t.Fatal(err)
	}
	s3, err := st.CaptureBaselineZip("DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.03", makeZip("S3"))
	if err != nil {
		t.Fatal(err)
	}

	// Set cap below total so non-production snapshots get cleaned, while s1 (production) survives.
	cfg := st.Config()
	cfg.MaxSpaceBytes = 1 << 20 // 1 MB (minimum valid), shrink below actual by setting directly for unit test
	st.mu.Lock()
	st.cfg.MaxSpaceBytes = 1024 // 1 KB -> forces cleanup of all non-production snapshots and triggers alert
	st.mu.Unlock()

	// rc5 §2.2(4): the cap removes only snapshots no baseline needs.
	// s3 is the newest formal release of its batch (the next batch's
	// baseline), so it stays with s1 (production); only s2 goes.
	deleted, alert := st.EnforceRetention()
	if !alert {
		t.Fatal("expected RetentionAlert=true when production snapshot keeps usage over cap")
	}
	if len(deleted) != 1 || deleted[0] != s2.Meta.ID {
		t.Fatalf("expected only s2 deleted, got %v", deleted)
	}
	// s1 MUST still exist and be loadable!
	if _, err := st.LoadSnapshot(s1.Meta.ID); err != nil {
		t.Fatalf("production snapshot s1 was deleted: %v", err)
	}
	if _, err := st.LoadSnapshot(s2.Meta.ID); err == nil {
		t.Fatal("non-production snapshot s2 should have been cleaned")
	}
	if _, err := st.LoadSnapshot(s3.Meta.ID); err != nil {
		t.Fatal("s3 is a needed baseline and must not be cleaned by the space cap")
	}
}
