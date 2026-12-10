package diffstore

import (
	"fmt"
	"strings"
)

// rc5 batch 6a (design-rc5-field-fixes §6.2): line diff by Myers'
// O(ND) algorithm in linear space (divide at the middle snake), on
// interned lines after stripping the common prefix and suffix. A work
// budget bounds pathological inputs: past it the rest of a region is
// reported as replaced, which is still a valid diff, only not minimal.
// The report keeps changed hunks with 3 lines of context.

const (
	maxDiffLines    = 100000   // per side; past it only "changed or not"
	diffContext     = 3        // context lines around a change
	myersWorkBudget = 40000000 // diagonal steps per file pair
	myersSmall      = 64       // N+M at or below: greedy with a trace
)

type myersRun struct {
	a, b   []int
	delA   []bool
	insB   []bool
	budget int
}

// lineEdits returns the full edit script turning a into b, with 1-based
// line numbers on each side.
func lineEdits(a, b []string) []DiffLine {
	ids := map[string]int{}
	intern := func(ls []string) []int {
		out := make([]int, len(ls))
		for i, l := range ls {
			id, ok := ids[l]
			if !ok {
				id = len(ids)
				ids[l] = id
			}
			out[i] = id
		}
		return out
	}
	m := &myersRun{a: intern(a), b: intern(b), delA: make([]bool, len(a)), insB: make([]bool, len(b)), budget: myersWorkBudget}
	m.compare(0, len(a), 0, len(b))
	out := make([]DiffLine, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && m.delA[i]:
			out = append(out, DiffLine{Op: "-", Text: a[i], OldLine: i + 1})
			i++
		case j < len(b) && m.insB[j]:
			out = append(out, DiffLine{Op: "+", Text: b[j], NewLine: j + 1})
			j++
		default:
			out = append(out, DiffLine{Op: " ", Text: a[i], OldLine: i + 1, NewLine: j + 1})
			i++
			j++
		}
	}
	return out
}

func (m *myersRun) replaceAll(a0, a1, b0, b1 int) {
	for i := a0; i < a1; i++ {
		m.delA[i] = true
	}
	for j := b0; j < b1; j++ {
		m.insB[j] = true
	}
}

func (m *myersRun) compare(a0, a1, b0, b1 int) {
	for a0 < a1 && b0 < b1 && m.a[a0] == m.b[b0] {
		a0++
		b0++
	}
	for a1 > a0 && b1 > b0 && m.a[a1-1] == m.b[b1-1] {
		a1--
		b1--
	}
	switch {
	case a0 == a1 || b0 == b1:
		m.replaceAll(a0, a1, b0, b1)
		return
	case m.budget <= 0:
		m.replaceAll(a0, a1, b0, b1)
		return
	case (a1-a0)+(b1-b0) <= myersSmall:
		m.greedy(a0, a1, b0, b1)
		return
	}
	x, y, ok := m.middleSnake(a0, a1, b0, b1)
	if !ok {
		m.replaceAll(a0, a1, b0, b1) // budget ran out inside the search
		return
	}
	if (x == a0 && y == b0) || (x == a1 && y == b1) {
		m.greedy(a0, a1, b0, b1) // only for D <= 2: the trace is tiny
		return
	}
	m.compare(a0, x, b0, y)
	m.compare(x, a1, y, b1)
}

// middleSnake runs the forward and backward searches until they meet
// and returns a point on an optimal path, strictly inside the region
// in all but the D <= 2 cases.
func (m *myersRun) middleSnake(a0, a1, b0, b1 int) (int, int, bool) {
	n, mm := a1-a0, b1-b0
	delta := n - mm
	odd := delta&1 != 0
	max := (n+mm+1)/2 + 1
	off := max + 1
	vf := make([]int, 2*off+1)
	vb := make([]int, 2*off+1)
	for d := 0; d <= max; d++ {
		m.budget -= 2*d + 1
		if m.budget < 0 {
			return 0, 0, false
		}
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && vf[off+k-1] < vf[off+k+1]) {
				x = vf[off+k+1]
			} else {
				x = vf[off+k-1] + 1
			}
			y := x - k
			for x < n && y < mm && m.a[a0+x] == m.b[b0+y] {
				x++
				y++
			}
			vf[off+k] = x
			if kr := delta - k; odd && kr >= -(d-1) && kr <= d-1 {
				if x+vb[off+kr] >= n {
					return a0 + x, b0 + y, true
				}
			}
		}
		for kr := -d; kr <= d; kr += 2 {
			var xr int
			if kr == -d || (kr != d && vb[off+kr-1] < vb[off+kr+1]) {
				xr = vb[off+kr+1]
			} else {
				xr = vb[off+kr-1] + 1
			}
			yr := xr - kr
			for xr < n && yr < mm && m.a[a1-1-xr] == m.b[b1-1-yr] {
				xr++
				yr++
			}
			vb[off+kr] = xr
			if k := delta - kr; !odd && k >= -d && k <= d {
				if vf[off+k]+xr >= n {
					return a1 - xr, b1 - yr, true
				}
			}
		}
	}
	return 0, 0, false
}

// greedy is the plain O(ND) forward search with a trace, for small
// regions.
func (m *myersRun) greedy(a0, a1, b0, b1 int) {
	n, mm := a1-a0, b1-b0
	max := n + mm
	off := max + 1
	v := make([]int, 2*off+1)
	var trace [][]int
	for d := 0; d <= max; d++ {
		m.budget -= 2*d + 1
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
				x = v[off+k+1]
			} else {
				x = v[off+k-1] + 1
			}
			y := x - k
			for x < n && y < mm && m.a[a0+x] == m.b[b0+y] {
				x++
				y++
			}
			v[off+k] = x
			if x >= n && y >= mm {
				m.backtrack(trace, d, k, off, a0, b0)
				return
			}
		}
	}
	m.replaceAll(a0, a1, b0, b1)
}

func (m *myersRun) backtrack(trace [][]int, d, k, off, a0, b0 int) {
	for ; d > 0; d-- {
		v := trace[d]
		var pk int
		if k == -d || (k != d && v[off+k-1] < v[off+k+1]) {
			pk = k + 1 // came down: an insertion
		} else {
			pk = k - 1 // came right: a deletion
		}
		px := v[off+pk]
		py := px - pk
		if pk == k+1 {
			m.insB[b0+py] = true
		} else {
			m.delA[a0+px] = true
		}
		k = pk
	}
}

// computeLineDiff returns the changed hunks of a text pair, or a note
// when a side is past the line limit.
func computeLineDiff(oldText, newText string) ([]DiffLine, string) {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	if len(oldLines) > maxDiffLines || len(newLines) > maxDiffLines {
		return nil, fmt.Sprintf("文件过大（超过 %d 万行），只比对是否变化", maxDiffLines/10000)
	}
	return hunks(lineEdits(oldLines, newLines)), ""
}

// hunks keeps changed lines with diffContext lines around them, each
// group under an "@@ -a,b +c,d @@" header.
func hunks(ops []DiffLine) []DiffLine {
	var out []DiffLine
	n := len(ops)
	for i := 0; i < n; {
		if ops[i].Op == " " {
			i++
			continue
		}
		start := max(0, i-diffContext)
		end := i
		for end < n {
			if ops[end].Op != " " {
				end++
				continue
			}
			run := end
			for run < n && ops[run].Op == " " {
				run++
			}
			if run < n && run-end <= 2*diffContext {
				end = run
				continue
			}
			end = min(n, end+diffContext)
			break
		}
		var oldStart, oldCount, newStart, newCount int
		for _, o := range ops[start:end] {
			if o.Op != "+" {
				if oldStart == 0 {
					oldStart = o.OldLine
				}
				oldCount++
			}
			if o.Op != "-" {
				if newStart == 0 {
					newStart = o.NewLine
				}
				newCount++
			}
		}
		out = append(out, DiffLine{Op: "@", Text: fmt.Sprintf("@@ -%s +%s @@", hunkRange(oldStart, oldCount), hunkRange(newStart, newCount))})
		out = append(out, ops[start:end]...)
		i = end
	}
	return out
}

func hunkRange(start, count int) string {
	if count == 1 {
		return fmt.Sprint(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
