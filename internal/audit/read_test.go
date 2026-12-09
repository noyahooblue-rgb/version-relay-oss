package audit

// F5 audit viewer reader tests: line parsing (incl. the
// Windows-path and task-id shapes), filters, and the corrupt-line
// tolerance. The lines use fictional users/paths only.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeAuditLog(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadEntriesParsesAllShapes(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	lines := strings.Join([]string{
		ts(-5*time.Minute) + " alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 成功",
		ts(-4*time.Minute) + " alice DEMO-USER-A 192.0.2.10 登录成功 /login 成功",
		ts(-3*time.Minute) + ` bob DEMO-USER-B 192.0.2.11 上传会话清理 F:\\VersionRelay\\data\\tmp 成功`,
		ts(-2*time.Minute) + " alice DEMO-USER-A 192.0.2.10 JFrog 上传 0123456789abcdef0123456789abcdef 成功",
		ts(-1*time.Minute) + " alice DEMO-USER-A 192.0.2.10 审计查看 - 共 3 条，返回 3 条",
		"this line has no timestamp at all and must be skipped",
		ts(0) + " alice DEMO-USER-A 192.0.2.10 删除版本 DEMO-演示项目/20261016/功能版本/V1.0 失败：目标不存在",
		"",
	}, "\n") + "\n"
	writeAuditLog(t, dir, "audit-"+now.Format("2006-01-02")+".log", lines)

	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if total != 6 {
		t.Fatalf("total = %d, want 6 (the garbage line and the blank line are skipped)", total)
	}
	if len(entries) != 6 {
		t.Fatalf("len = %d, want 6", len(entries))
	}
	// Newest first.
	if !entries[0].Time.After(entries[1].Time) {
		t.Fatal("entries must be newest-first")
	}
	byAction := map[string]Entry{}
	for _, e := range entries {
		byAction[e.Action] = e
	}
	seal := byAction["封版"]
	if seal.Login != "alice" || seal.Name != "DEMO-USER-A" || seal.IP != "192.0.2.10" ||
		seal.Object != "DEMO-演示项目/20261016/功能版本" || seal.Result != "成功" {
		t.Fatalf("seal entry parsed wrong: %+v", seal)
	}
	// The Windows path is unescaped (doubled backslashes collapse).
	clean := byAction["上传会话清理"]
	if clean.Login != "bob" || clean.Object != `F:\VersionRelay\data\tmp` {
		t.Fatalf("windows-path entry parsed wrong: %+v", clean)
	}
	// The 32-hex task id is the path token.
	up := byAction["JFrog 上传"]
	if up.Object != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("task-id entry parsed wrong: %+v", up)
	}
	// A lone "-" is the path token.
	view := byAction["审计查看"]
	if view.Object != "-" || view.Result != "共 3 条，返回 3 条" {
		t.Fatalf("dash-path entry parsed wrong: %+v", view)
	}
}

func TestReadEntriesFiltersAndLimit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, ts(time.Duration(-i)*time.Minute)+" alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 成功")
	}
	for i := 0; i < 3; i++ {
		lines = append(lines, ts(time.Duration(-10-i)*time.Minute)+" bob DEMO-USER-B 192.0.2.11 解封 DEMO-演示项目/20261016/功能版本 成功")
	}
	writeAuditLog(t, dir, "audit-"+now.Format("2006-01-02")+".log", strings.Join(lines, "\n")+"\n")

	// User filter matches the login name.
	_, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), User: "bob"})
	if err != nil || total != 3 {
		t.Fatalf("user=bob total = %d, err = %v, want 3", total, err)
	}
	// …and the display name.
	_, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), User: "DEMO-USER-B"})
	if err != nil || total != 3 {
		t.Fatalf("user=DEMO-USER-B total = %d, err = %v, want 3", total, err)
	}
	// Action filter.
	_, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), Action: "解封"})
	if err != nil || total != 3 {
		t.Fatalf("action=解封 total = %d, err = %v, want 3", total, err)
	}
	// Time window.
	_, total, err = ReadEntries(dir, Filter{From: now.Add(-6 * time.Minute), To: now.Add(time.Hour)})
	if err != nil || total != 5 {
		t.Fatalf("last-6-minutes total = %d, err = %v, want 5", total, err)
	}
	// Pagination (S8-2, — this replaces
	// the pre-0.8.2 Limit truncation semantics; 口径变更来源):
	// PageSize is shrunk to 2 here so the
	// paging is observable; Total still counts everything.
	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), Page: 1, PageSize: 2})
	if err != nil || total != 8 || len(entries) != 2 {
		t.Fatalf("page 1: total = %d len = %d err = %v, want 8/2", total, len(entries), err)
	}
	entries, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), Page: 2, PageSize: 2})
	if err != nil || total != 8 || len(entries) != 2 {
		t.Fatalf("page 2: total = %d len = %d err = %v, want 8/2", total, len(entries), err)
	}
	// Pages are disjoint and stay newest-first across the seam.
	if !entries[0].Time.Before(now.Add(-time.Minute)) {
		t.Fatalf("page 2 must continue older than page 1, first = %v", entries[0].Time)
	}
	// A page past the end is empty, not an error.
	entries, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), Page: 99, PageSize: 2})
	if err != nil || total != 8 || len(entries) != 0 {
		t.Fatalf("page 99: total = %d len = %d err = %v, want 8/0", total, len(entries), err)
	}
	// Object filter matches the path substring.
	_, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), Object: "功能版本"})
	if err != nil || total != 8 {
		t.Fatalf("object=功能版本 total = %d, err = %v, want 8", total, err)
	}
	_, total, err = ReadEntries(dir, Filter{From: now.Add(-time.Hour), Object: "不存在的路径"})
	if err != nil || total != 0 {
		t.Fatalf("object=不存在的路径 total = %d, err = %v, want 0", total, err)
	}
}

func TestYF4ReadEntriesParsesJSONLines(t *testing.T) {
	// S8-1: 0.8.2+ lines are one JSON
	// object per line and parse directly — including field
	// values with spaces, which the old text format had to
	// escape.
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	w, err := NewDailyWriter(dir, "audit-")
	if err != nil {
		t.Fatal(err)
	}
	w.WriteRecord(Record{
		Time:  now.Add(-time.Minute).Format(time.RFC3339),
		Login: "alice", Name: "张 三", IP: "192.0.2.10",
		Action: "封版", Object: "DEMO-演示项目/20261016/功能版本", Result: "成功",
	})
	w.Close()

	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 || len(entries) != 1 {
		t.Fatalf("total = %d len = %d, want 1/1", total, len(entries))
	}
	e := entries[0]
	if e.Login != "alice" || e.Name != "张 三" || e.IP != "192.0.2.10" ||
		e.Action != "封版" || e.Object != "DEMO-演示项目/20261016/功能版本" || e.Result != "成功" {
		t.Fatalf("JSON entry parsed wrong: %+v", e)
	}
	if e.Legacy || e.Raw != "" {
		t.Fatalf("JSON entry must not be legacy: %+v", e)
	}
}

func TestReadEntriesUnparseableLineSurfacesAsLegacy(t *testing.T) {
	// S8-1: a pre-0.8.2 text line that cannot be parsed into
	// fields still surfaces with legacy=true and the raw line,
	// as long as its leading timestamp parses; a line without a
	// timestamp cannot be placed and stays skipped.
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-time.Minute).Format(time.RFC3339)
	lines := strings.Join([]string{
		ts + " alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 成功",
		ts + " - console", // too few fields for the text parse
		"garbage without any timestamp",
	}, "\n") + "\n"
	writeAuditLog(t, dir, "audit-"+now.Format("2006-01-02")+".log", lines)

	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(entries) != 2 {
		t.Fatalf("total = %d len = %d, want 2/2 (parsed + legacy raw)", total, len(entries))
	}
	var legacy *Entry
	for i := range entries {
		if entries[i].Legacy {
			legacy = &entries[i]
		}
	}
	if legacy == nil {
		t.Fatalf("no legacy entry in %+v", entries)
	}
	if legacy.Raw != ts+" - console" || !legacy.Time.Equal(now.Add(-time.Minute)) {
		t.Fatalf("legacy entry = %+v, want the raw line at its timestamp", legacy)
	}
}

func TestReadEntriesSkipsOverlongLines(t *testing.T) {
	// walkthrough, B4: a single over-long line must
	// be skipped like any other unparseable line — the records
	// AFTER it stay readable. 200KB exceeds bufio.Scanner's
	// default 64KB token cap; the 2MB line also exceeds the
	// raised 1MB cap the reader previously used, under which the
	// whole query aborted with an error.
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	lines := strings.Join([]string{
		ts(-3*time.Minute) + " alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 成功",
		strings.Repeat("x", 200*1024),
		ts(-2*time.Minute) + " alice DEMO-USER-A 192.0.2.10 解封 DEMO-演示项目/20261016/功能版本 成功",
		strings.Repeat("y", 2*1024*1024),
		ts(-1*time.Minute) + " bob DEMO-USER-B 192.0.2.11 登录成功 /login 成功",
		"",
	}, "\n") + "\n"
	writeAuditLog(t, dir, "audit-"+now.Format("2006-01-02")+".log", lines)

	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(entries) != 3 {
		t.Fatalf("total = %d len = %d, want 3/3 (both over-long lines skipped, all real records kept)", total, len(entries))
	}
	// The record after the 200KB line and the record after the
	// 2MB line are both present.
	actions := map[string]bool{}
	for _, e := range entries {
		actions[e.Action] = true
	}
	for _, want := range []string{"封版", "解封", "登录成功"} {
		if !actions[want] {
			t.Fatalf("action %q missing after over-long lines: %v", want, actions)
		}
	}
}

func TestReadEntriesDropsLineOverMemoryCap(t *testing.T) {
	// walkthrough, B4 follow-up: a line over the
	// 4MB retention cap is dropped WHOLE — its remainder is
	// consumed and discarded, it is never parsed (even though
	// its retained prefix alone would parse as a record), and
	// the records after it still read.
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	overCap := ts(-2*time.Minute) + " alice DEMO-USER-A 192.0.2.10 封版 DEMO-演示项目/20261016/功能版本 " +
		strings.Repeat("z", 5*1024*1024)
	lines := strings.Join([]string{
		ts(-3*time.Minute) + " alice DEMO-USER-A 192.0.2.10 登录成功 /login 成功",
		overCap,
		ts(-1*time.Minute) + " bob DEMO-USER-B 192.0.2.11 解封 DEMO-演示项目/20261016/功能版本 成功",
		"",
	}, "\n") + "\n"
	writeAuditLog(t, dir, "audit-"+now.Format("2006-01-02")+".log", lines)

	entries, total, err := ReadEntries(dir, Filter{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 || len(entries) != 2 {
		t.Fatalf("total = %d len = %d, want 2/2 (over-cap line dropped whole, neighbours kept)", total, len(entries))
	}
	for _, e := range entries {
		if e.Action == "封版" {
			t.Fatalf("over-cap line produced an entry: %+v", e)
		}
	}
	actions := map[string]bool{}
	for _, e := range entries {
		actions[e.Action] = true
	}
	for _, want := range []string{"登录成功", "解封"} {
		if !actions[want] {
			t.Fatalf("action %q missing around the over-cap line: %v", want, actions)
		}
	}
}

func TestReadEntriesMissingDirIsEmpty(t *testing.T) {
	entries, total, err := ReadEntries(t.TempDir(), Filter{})
	if err != nil || total != 0 || len(entries) != 0 {
		t.Fatalf("missing dir: total = %d len = %d err = %v, want empty, no error", total, len(entries), err)
	}
}
