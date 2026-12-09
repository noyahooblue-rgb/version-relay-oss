package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// buildFixture creates the fictional four-level tree from plan §8.0:
// DEMO-演示项目/{批次}/{正式版本|功能版本}/{版本号}/files (all names fictional).
func buildFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dirs := []string{
		filepath.Join(root, "DEMO-演示项目", "DEMO-BATCH-001", "正式版本", "V1.0.0-demo"),
		filepath.Join(root, "DEMO-演示项目", "DEMO-BATCH-001", "功能版本", "V1.1.0-beta"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(dirs[0], "安装说明.txt"): "虚构安装说明\n",
		filepath.Join(dirs[0], "程序包.bin"):  "fictional-binary-content",
		filepath.Join(dirs[1], "测试数据.csv"): "a,b,c\n1,2,3\n",
	}
	for p, c := range files {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestValidateSegmentRejects(t *testing.T) {
	bad := []string{
		"", ".", "..",
		"a:b", "a.txt:stream", // colon / ADS form (§4.4.2)
		"a<b", "a>b", `a"b`, "a|b", "a?b", "a*b",
		`a\b`, "a/b",
		"a\x01b", "a\x7fb", // control characters
		"CON", "con", "CON.txt", "PrN", "AUX", "NUL", "COM1", "com9.log", "LPT1", "lpt9.txt",
		"trail ", "trail.", // trailing space/dot
	}
	for _, seg := range bad {
		if err := ValidateSegment(seg); !errors.Is(err, ErrInvalid) {
			t.Errorf("ValidateSegment(%q) = %v, want ErrInvalid", seg, err)
		}
	}
}

func TestValidateSegmentAccepts(t *testing.T) {
	good := []string{
		"DEMO-演示项目", "正式版本", "功能版本",
		"DEMO-BATCH-001", "V1.0.0-demo",
		"安装说明.txt", "程序包.bin", "a b.txt", "report (final).pdf",
		"console.log", "COM10", "LPT0",
	}
	for _, seg := range good {
		if err := ValidateSegment(seg); err != nil {
			t.Errorf("ValidateSegment(%q) = %v, want nil", seg, err)
		}
	}
}

func TestSplitRelRejectsTraversal(t *testing.T) {
	bad := []string{
		"../etc", "a/../../b", "a//b", "/abs/path",
		`\\server\share`, "C:/windows", "C:\\windows",
		"DEMO-演示项目/../DEMO-演示项目",
	}
	for _, rel := range bad {
		if _, err := SplitRel(rel); !errors.Is(err, ErrInvalid) {
			t.Errorf("SplitRel(%q) err = %v, want ErrInvalid", rel, err)
		}
	}
	if segs, err := SplitRel("DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0.0-demo"); err != nil || len(segs) != 4 {
		t.Errorf("SplitRel(valid) = %v, %v", segs, err)
	}
	if segs, err := SplitRel(""); err != nil || segs != nil {
		t.Errorf("SplitRel(\"\") = %v, %v, want nil,nil (root)", segs, err)
	}
}

func TestResolveChineseTree(t *testing.T) {
	root := buildFixture(t)
	st, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	segs, _ := SplitRel("DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0.0-demo/安装说明.txt")
	abs, err := st.Resolve(segs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("resolved path does not exist: %v", err)
	}
	if !WithinRoot(st.Root(), abs) {
		t.Fatalf("resolved path %q not within root %q", abs, st.Root())
	}
}

func TestResolveSymlinkEscapeRejected(t *testing.T) {
	root := buildFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "DEMO-演示项目", "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink not permitted here: %v", err)
	}
	st, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	segs, _ := SplitRel("DEMO-演示项目/escape/secret.txt")
	if _, err := st.Resolve(segs); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Resolve via symlink = %v, want ErrForbidden", err)
	}
	// A symlink inside the tree pointing elsewhere inside the tree is
	// rejected too (§4.4.5: all reparse points, all targets).
	link2 := filepath.Join(root, "DEMO-演示项目", "inner-link")
	if err := os.Symlink(filepath.Join(root, "DEMO-演示项目", "DEMO-BATCH-001"), link2); err == nil {
		segs2, _ := SplitRel("DEMO-演示项目/inner-link")
		if _, err := st.Resolve(segs2); !errors.Is(err, ErrForbidden) {
			t.Fatalf("Resolve inner symlink = %v, want ErrForbidden", err)
		}
	}
}

func TestWithinRootBoundary(t *testing.T) {
	root := string(filepath.Separator) + filepath.Join("srv", "root")
	if !WithinRoot(root, root) {
		t.Error("root itself must be within root")
	}
	if !WithinRoot(root, filepath.Join(root, "a", "b")) {
		t.Error("child must be within root")
	}
	evil := string(filepath.Separator) + filepath.Join("srv", "root_evil", "x")
	if WithinRoot(root, evil) {
		t.Error("sibling root_evil must NOT pass the prefix check")
	}
}

func TestIsHidden(t *testing.T) {
	if !IsHidden([]string{"a", ".git"}) {
		t.Error(".git segment must be hidden")
	}
	if IsHidden([]string{"DEMO-演示项目", "正式版本"}) {
		t.Error("normal segments must not be hidden")
	}
}
