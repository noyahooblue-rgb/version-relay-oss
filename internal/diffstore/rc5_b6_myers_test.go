package diffstore

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rc5 batch 6a (design-rc5-field-fixes §6.2): Myers line diff, changed
// hunks with 3 lines of context, 100k-line limit stated, not truncated.

func b6Lines(n int, f func(i int) string) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		b.WriteString(f(i))
		b.WriteByte('\n')
	}
	return b.String()
}

func b6XML(i int) string { return fmt.Sprintf(`  <entry key="demo.key.%05d" value="v%d"/>`, i, i) }

// §6.2 acceptance 1: a 5000-line XML changed at line 4000 shows exactly
// that hunk.
func TestRC5B6FarChangeShown(t *testing.T) {
	oldT := b6Lines(5000, b6XML)
	newT := b6Lines(5000, func(i int) string {
		if i == 4000 {
			return `  <entry key="demo.key.04000" value="changed"/>`
		}
		return b6XML(i)
	})
	lines, note := computeLineDiff(oldT, newT)
	if note != "" {
		t.Fatalf("note %q for a 5000-line file", note)
	}
	var dels, adds, ctx, hunks int
	for _, l := range lines {
		switch l.Op {
		case "-":
			dels++
			if l.OldLine != 4000 || !strings.Contains(l.Text, `value="v4000"`) {
				t.Fatalf("deleted line %+v, want old line 4000", l)
			}
		case "+":
			adds++
			if l.NewLine != 4000 || !strings.Contains(l.Text, "changed") {
				t.Fatalf("added line %+v, want new line 4000", l)
			}
		case " ":
			ctx++
		case "@":
			hunks++
		}
		if strings.Contains(l.Text, "省略") {
			t.Fatalf("truncation marker in output: %+v", l)
		}
	}
	if dels != 1 || adds != 1 || ctx != 6 || hunks != 1 {
		t.Fatalf("got %d -, %d +, %d context, %d hunks; want 1, 1, 6, 1", dels, adds, ctx, hunks)
	}
}

// §6.2 acceptance 2: 100k lines in <= 2 s; past the limit the report says
// so instead of showing a misleading head.
func TestRC5B6HundredThousandLines(t *testing.T) {
	oldT := b6Lines(100000, b6XML)
	newT := b6Lines(100000, func(i int) string {
		if i == 10 || i == 50000 || i == 99990 {
			return "  <changed/>"
		}
		return b6XML(i)
	})
	t0 := time.Now()
	lines, note := computeLineDiff(oldT, newT)
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("100k-line diff took %v", d)
	}
	hunks := 0
	for _, l := range lines {
		if l.Op == "@" {
			hunks++
		}
	}
	if note != "" || hunks != 3 {
		t.Fatalf("note=%q hunks=%d, want 3 hunks", note, hunks)
	}
	lines, note = computeLineDiff(oldT+"extra\n", newT)
	if len(lines) != 0 || !strings.Contains(note, "文件过大") {
		t.Fatalf("over the limit: %d lines, note %q", len(lines), note)
	}
}

// A pathological pair (nothing in common) stays bounded and the edit
// script is still a valid transformation.
func TestRC5B6WorstCaseBounded(t *testing.T) {
	a := strings.Split(strings.TrimSuffix(b6Lines(20000, func(i int) string { return fmt.Sprintf("a%d", i) }), "\n"), "\n")
	b := strings.Split(strings.TrimSuffix(b6Lines(20000, func(i int) string {
		if i%3 == 0 {
			return fmt.Sprintf("a%d", i)
		}
		return fmt.Sprintf("b%d", i)
	}), "\n"), "\n")
	t0 := time.Now()
	ops := lineEdits(a, b)
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("worst case took %v", d)
	}
	var gotA, gotB []string
	for _, o := range ops {
		switch o.Op {
		case " ":
			gotA, gotB = append(gotA, o.Text), append(gotB, o.Text)
		case "-":
			gotA = append(gotA, o.Text)
		case "+":
			gotB = append(gotB, o.Text)
		}
	}
	if strings.Join(gotA, "\n") != strings.Join(a, "\n") || strings.Join(gotB, "\n") != strings.Join(b, "\n") {
		t.Fatal("edit script does not reproduce both sides")
	}
}

var gitHunkRe = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// gitChanged returns the deleted old and added new line numbers that
// git diff --no-index reports.
func gitChanged(t *testing.T, oldT, newT string) (map[int]bool, map[int]bool) {
	t.Helper()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	_ = os.WriteFile(a, []byte(oldT), 0o644)
	_ = os.WriteFile(b, []byte(newT), 0o644)
	out, _ := exec.Command("git", "diff", "--no-index", "--no-color", "-U0", "--diff-algorithm=myers", a, b).Output()
	dels, adds := map[int]bool{}, map[int]bool{}
	for _, m := range gitHunkRe.FindAllStringSubmatch(string(out), -1) {
		os, _ := strconv.Atoi(m[1])
		oc := 1
		if m[2] != "" {
			oc, _ = strconv.Atoi(m[2])
		}
		ns, _ := strconv.Atoi(m[3])
		nc := 1
		if m[4] != "" {
			nc, _ = strconv.Atoi(m[4])
		}
		for i := 0; i < oc; i++ {
			dels[os+i] = true
		}
		for i := 0; i < nc; i++ {
			adds[ns+i] = true
		}
	}
	return dels, adds
}

// §6.2 acceptance 3: the changed line sets match git diff --no-index on
// three samples.
func TestRC5B6MatchesGitDiff(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	split := func(t string) []string { return strings.Split(strings.TrimSuffix(t, "\n"), "\n") }
	join := func(l []string) string { return strings.Join(l, "\n") + "\n" }
	base := split(b6Lines(300, b6XML))
	// Sample 0: one line inserted after 19, lines 120-123 replaced by
	// four new ones, line 250 deleted.
	var s0 []string
	for i, l := range base {
		n := i + 1
		if n == 20 {
			s0 = append(s0, "  <inserted/>")
		}
		switch {
		case n >= 120 && n <= 123:
			s0 = append(s0, fmt.Sprintf("  <block n=\"%d\"/>", n))
		case n == 250:
		default:
			s0 = append(s0, l)
		}
	}
	// Sample 1: 50 lines removed from the middle.
	base1 := split(b6Lines(1200, b6XML))
	s1 := append(append([]string{}, base1[:600]...), base1[650:]...)
	samples := [][2]string{
		{join(base), join(s0)},
		{join(base1), join(s1)},
		{b6Lines(800, func(i int) string { return fmt.Sprintf("SELECT c%d FROM demo_t WHERE id = %d;", i, i) }),
			b6Lines(800, func(i int) string {
				if i%97 == 0 {
					return fmt.Sprintf("SELECT c%d, extra FROM demo_t WHERE id = %d;", i, i)
				}
				return fmt.Sprintf("SELECT c%d FROM demo_t WHERE id = %d;", i, i)
			})},
	}
	for k, s := range samples {
		wantDel, wantAdd := gitChanged(t, s[0], s[1])
		ops := lineEdits(strings.Split(strings.TrimSuffix(s[0], "\n"), "\n"), strings.Split(strings.TrimSuffix(s[1], "\n"), "\n"))
		gotDel, gotAdd := map[int]bool{}, map[int]bool{}
		for _, o := range ops {
			if o.Op == "-" {
				gotDel[o.OldLine] = true
			} else if o.Op == "+" {
				gotAdd[o.NewLine] = true
			}
		}
		if fmt.Sprint(gotDel) != fmt.Sprint(wantDel) || fmt.Sprint(gotAdd) != fmt.Sprint(wantAdd) {
			t.Fatalf("sample %d: deleted %v added %v; git: %v %v", k, gotDel, gotAdd, wantDel, wantAdd)
		}
	}
}
