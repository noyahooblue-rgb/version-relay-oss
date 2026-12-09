// Command traceability generates docs/traceability-0.8.md from the
// requirement registry docs/traceability-registry.json plus every test
// identifier found in the repo:
//
//   - Go test function names in *_test.go files
//   - walk assertion labels: check('...') in tools/walk/*.js
//   - walk script file names in tools/walk/*.js
//   - script harness case labels: begin_case '...' in scripts/tests/run_tests.sh
//
// Usage (from the repo root):
//
//	go run ./tools/traceability
//
// The output is deterministic: running it twice in a row leaves the
// tree unchanged. A registry match token that no longer matches any
// identifier is a hard error, so the registry cannot silently rot
// when a test is renamed.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type entry struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Source         string   `json:"source"`
	Criteria       *string  `json:"criteria"`
	CriteriaStatus string   `json:"criteria_status"`
	PendingQ       string   `json:"pending_question"`
	Match          []string `json:"match"`
	Partial        bool     `json:"partial"`
	Note           string   `json:"note"`
}

type group struct {
	ID      string  `json:"id"`
	Title   string  `json:"title"`
	Entries []entry `json:"entries"`
}

type registry struct {
	Version string  `json:"version"`
	Note    string  `json:"note"`
	Groups  []group `json:"groups"`
}

type ident struct {
	Text  string
	Kind  string // Go 测试 / 走查断言 / 走查脚本 / 脚本用例
	Where string // repo-relative path
}

var (
	goTestRe   = regexp.MustCompile(`func (Test[A-Za-z0-9_]+)\(`)
	walkCheck1 = regexp.MustCompile(`check\('([^']*)'`)
	walkCheck2 = regexp.MustCompile(`check\("([^"]*)"`)
	caseRe     = regexp.MustCompile(`begin_case '([^']*)'`)
)

func collectIdents(root string) ([]ident, error) {
	var out []ident
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		for _, m := range goTestRe.FindAllSubmatch(b, -1) {
			out = append(out, ident{Text: string(m[1]), Kind: "Go 测试", Where: rel})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	walkDir := filepath.Join(root, "tools", "walk")
	files, err := filepath.Glob(filepath.Join(walkDir, "*.js"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		out = append(out, ident{Text: filepath.Base(f), Kind: "走查脚本", Where: rel})
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		for _, re := range []*regexp.Regexp{walkCheck1, walkCheck2} {
			for _, m := range re.FindAllSubmatch(b, -1) {
				out = append(out, ident{Text: string(m[1]), Kind: "走查断言", Where: rel})
			}
		}
	}
	harness := filepath.Join(root, "scripts", "tests", "run_tests.sh")
	if b, err := os.ReadFile(harness); err == nil {
		rel, _ := filepath.Rel(root, harness)
		for _, m := range caseRe.FindAllSubmatch(b, -1) {
			out = append(out, ident{Text: string(m[1]), Kind: "脚本用例", Where: rel})
		}
	}
	return out, nil
}

// tokenMatches reports whether text contains token at a position where
// the following byte is not a digit, so that e.g. token "FB1" does not
// match an identifier carrying "FB10".
func tokenMatches(text, token string) bool {
	for from := 0; from+len(token) <= len(text); {
		i := strings.Index(text[from:], token)
		if i < 0 {
			return false
		}
		end := from + i + len(token)
		if end == len(text) || text[end] < '0' || text[end] > '9' {
			return true
		}
		from = from + i + 1
	}
	return false
}

func cell(s string) string {
	s = strings.ReplaceAll(s, "|", "｜")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	regPath := filepath.Join(root, "docs", "traceability-registry.json")
	raw, err := os.ReadFile(regPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "traceability:", err)
		os.Exit(1)
	}
	var reg registry
	if err := json.Unmarshal(raw, &reg); err != nil {
		fmt.Fprintln(os.Stderr, "traceability: registry parse:", err)
		os.Exit(1)
	}
	idents, err := collectIdents(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "traceability:", err)
		os.Exit(1)
	}

	type resolved struct {
		e     entry
		found []ident
	}
	var groupsOut [][]resolved
	var dead []string
	total, covered, partial, uncovered := 0, 0, 0, 0
	var pendingList []entry
	var uncoveredList []entry
	for _, g := range reg.Groups {
		var rs []resolved
		for _, e := range g.Entries {
			total++
			seen := map[string]bool{}
			var found []ident
			for _, tok := range e.Match {
				hit := false
				for _, id := range idents {
					if tokenMatches(id.Text, tok) {
						hit = true
						key := id.Kind + "\x00" + id.Text + "\x00" + id.Where
						if !seen[key] {
							seen[key] = true
							found = append(found, id)
						}
					}
				}
				if !hit {
					dead = append(dead, e.ID+" -> "+tok)
				}
			}
			sort.Slice(found, func(i, j int) bool {
				if found[i].Kind != found[j].Kind {
					return found[i].Kind < found[j].Kind
				}
				if found[i].Text != found[j].Text {
					return found[i].Text < found[j].Text
				}
				return found[i].Where < found[j].Where
			})
			rs = append(rs, resolved{e: e, found: found})
			switch {
			case e.CriteriaStatus == "pending":
				pendingList = append(pendingList, e)
			case len(found) == 0:
				uncovered++
				uncoveredList = append(uncoveredList, e)
			case e.Partial:
				partial++
			default:
				covered++
			}
		}
		groupsOut = append(groupsOut, rs)
	}
	if len(dead) > 0 {
		fmt.Fprintln(os.Stderr, "traceability: registry match tokens with no matching test identifier (registry is stale, update docs/traceability-registry.json):")
		for _, d := range dead {
			fmt.Fprintln(os.Stderr, "  -", d)
		}
		os.Exit(1)
	}

	var b strings.Builder
	b.WriteString("# 需求对照表（0.8 系列）\n\n")
	b.WriteString("<!-- 本文件由 tools/traceability 自动生成，请勿手工编辑。登记源：docs/traceability-registry.json；重跑：go run ./tools/traceability -->\n\n")
	b.WriteString("口径：每条需求有编号、需求要点与验收标准，测试名/走查标识带需求关联；无用例的需求标红；验收标准未明的条目只列入待补一节，不自行 interpret。\n\n")
	fmt.Fprintf(&b, "汇总：登记 %d 条；✅ 已覆盖 %d 条；⚠️ 部分覆盖 %d 条；🔴 无用例 %d 条；⏳ 待补写标准 %d 条。\n\n", total, covered, partial, uncovered, len(pendingList))

	for gi, g := range reg.Groups {
		fmt.Fprintf(&b, "## %s\n\n", cell(g.Title))
		b.WriteString("| ID | 需求 | 来源 | 验收标准 | 覆盖证据（测试/走查标识） | 状态 |\n")
		b.WriteString("|---|---|---|---|---|---|\n")
		for _, r := range groupsOut[gi] {
			e := r.e
			crit := "（待补写，见文末）"
			if e.Criteria != nil {
				crit = *e.Criteria
			}
			var ev strings.Builder
			if len(r.found) == 0 {
				ev.WriteString("—")
			} else {
				shown := r.found
				extra := 0
				if len(shown) > 6 {
					extra = len(shown) - 6
					shown = shown[:6]
				}
				for i, id := range shown {
					if i > 0 {
						ev.WriteString("<br>")
					}
					fmt.Fprintf(&ev, "%s（%s：%s）", cell(id.Text), id.Kind, id.Where)
				}
				if extra > 0 {
					fmt.Fprintf(&ev, "<br>…另 %d 项", extra)
				}
			}
			status := "✅ 已覆盖"
			switch {
			case e.CriteriaStatus == "pending":
				status = "⏳ 待补标准"
			case len(r.found) == 0:
				status = "🔴 无用例"
			case e.Partial:
				status = "⚠️ 部分覆盖"
			}
			note := ""
			if e.Note != "" {
				note = "<br>注：" + cell(e.Note)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", e.ID, cell(e.Title), cell(e.Source), cell(crit)+note, ev.String(), status)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 🔴 无用例清单（标准已明、尚无对应用例）\n\n")
	if len(uncoveredList) == 0 {
		b.WriteString("（无）\n\n")
	} else {
		for _, e := range uncoveredList {
			fmt.Fprintf(&b, "- **%s** %s（来源：%s）\n", e.ID, cell(e.Title), cell(e.Source))
		}
		b.WriteString("\n")
	}

	b.WriteString("## ⏳ 待补写验收标准\n\n")
	if len(pendingList) == 0 {
		b.WriteString("（无）\n\n")
	} else {
		for _, e := range pendingList {
			fmt.Fprintf(&b, "- **%s** %s（来源：%s）：%s\n", e.ID, cell(e.Title), cell(e.Source), cell(e.PendingQ))
		}
		b.WriteString("\n")
	}
	b.WriteString("同步登记于 docs/decisions-pending.md「待补写：需求对照表的验收标准」一节。\n")

	out := filepath.Join(root, "docs", "traceability-0.8.md")
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "traceability:", err)
		os.Exit(1)
	}
	fmt.Printf("traceability: wrote %s (登记 %d 条：已覆盖 %d、部分覆盖 %d、无用例 %d、待补标准 %d)\n", out, total, covered, partial, uncovered, len(pendingList))
}
