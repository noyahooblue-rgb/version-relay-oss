package diffstore

import (
	"archive/zip"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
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

	// 0.9.4: a third-party jar has its own list, an opened jar is
	// no change of its own, and what lies beside the
	// module jars is only counted.
	beside := func(p string) bool {
		return strings.Contains(p, "/lib/thirdparty-") || strings.HasSuffix(p, "/demo-util-1.0.jar") || !strings.Contains(p, "!/BOOT-INF/") && !strings.HasSuffix(p, ".yml")
	}
	expAdded = slices.DeleteFunc(expAdded, beside)
	expDeleted = slices.DeleteFunc(expDeleted, beside)
	expModified = slices.DeleteFunc(expModified, beside)
	if !reflect.DeepEqual(gotAdded, expAdded) {
		t.Fatalf("added mismatch:\ngot = %v\nwant= %v", gotAdded, expAdded)
	}
	if !reflect.DeepEqual(gotDeleted, expDeleted) {
		t.Fatalf("deleted mismatch:\ngot = %v\nwant= %v", gotDeleted, expDeleted)
	}
	if !reflect.DeepEqual(gotModified, expModified) {
		t.Fatalf("modified mismatch:\ngot = %v\nwant= %v", gotModified, expModified)
	}

	// Verify third-party jars are matched by artifact+version (rc6 B4: 2.1 -> 2.2 = 1 upgraded entry).
	if len(rep.ThirdPartyJars) != 1 || rep.ThirdPartyJars[0].ChangeType != "upgraded" || rep.ThirdPartyJars[0].OldVersion != "2.1" || rep.ThirdPartyJars[0].NewVersion != "2.2" {
		t.Fatalf("expected 1 upgraded third-party jar (2.1 -> 2.2), got %+v", rep.ThirdPartyJars)
	}

	// rc5 §4.3(3) (user decision D-2, 12-09): the SQL list holds only
	// mapper/sqlMap XML statements of the own range. The sample's .sql
	// scripts and class constants are no longer listed; its one mapper
	// change is the new ReportMapper.addReport.
	var got []string
	for _, sc := range rep.SQLChanges {
		t.Logf("SQL [%s] (%s) %s | before=%q | after=%q", sc.ChangeType, sc.SourceKind, sc.Key, sc.Before, sc.After)
		if sc.SourceKind != SQLSourceMapperXML {
			t.Fatalf("SQL change from %q: %+v", sc.SourceKind, sc)
		}
		got = append(got, sc.ChangeType+" "+sc.Key)
	}
	if strings.Join(got, ",") != "added com.demo.app.mapper.ReportMapper.addReport" {
		t.Fatalf("SQL changes = %v, want only the added ReportMapper.addReport", got)
	}
}

func TestSQLNormalizationIgnoresWhitespaceAndCase(t *testing.T) {
	// rc5 §4.3(4): whitespace and keyword case outside quotes do not
	// count; a literal inside quotes does.
	a := NormalizeSQL("  select   id, name\n  from  demo_user\n  where status = 'A' ; ")
	b := NormalizeSQL("SELECT id, name FROM demo_user WHERE status = 'A';")
	if a != b {
		t.Fatalf("whitespace/case-only edit counted: %q vs %q", a, b)
	}
	if NormalizeSQL("SELECT 1 FROM t WHERE s = 'a'") == NormalizeSQL("SELECT 1 FROM t WHERE s = 'A'") {
		t.Fatal("literal case change swallowed")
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
