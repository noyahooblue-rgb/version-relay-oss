package diffstore

// The version-name rule is a setting, so another product can be served
// without a code change (0.9.0). The same rule runs in Go (snapshots,
// home page, cleanup) and in the browser (web/static/app.js groups the
// cards with it), so a new rule may only use syntax that both regexp
// engines read the same way.

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"unicode"
)

const maxVersionPatternLen = 500

// VersionRulePreset is one ready-made rule offered on the settings page.
type VersionRulePreset struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Example string `json:"example"`
	Pattern string `json:"pattern"`
}

// VersionRulePresets lists the ready-made rules, strictest first: the
// first one that recognises every sample is the one to suggest.
func VersionRulePresets() []VersionRulePreset {
	return []VersionRulePreset{
		{"standard", "地区-产品_V版本_B构建", "DEMO-G-APP_V01.1Y_B44.10", DefaultVersionPattern},
		{"no_region", "产品_V版本_B构建", "DEMOAPP_V2.3.1_B8", `^(?P<app>[A-Za-z0-9_-]+)_V(?P<ver>[0-9A-Za-z.]+)_B(?P<build>[0-9]+(?:\.[0-9]+)*)$`},
		{"loose", "产品-版本-构建，V 和 B 大小写不限", "demo-app-v2.3.1-b8", `^(?P<app>[A-Za-z][A-Za-z0-9_-]*?)[-_][vV]?(?P<ver>[0-9]+(?:\.[0-9A-Za-z]+)*)[-_.][bB](?:uild)?[-_.]?(?P<build>[0-9]+(?:\.[0-9]+)*)$`},
		{"semver", "产品-版本，最后一段数字当构建号", "demo-app-2.3.18", `^(?P<app>[A-Za-z][A-Za-z0-9_-]*?)[-_][vV]?(?P<ver>[0-9]+(?:\.[0-9]+)*)\.(?P<build>[0-9]+)$`},
	}
}

// CheckVersionRule vets a rule an administrator is about to save. It is
// stricter than Config.Validate on purpose: Validate also judges a
// config.json written by an older version, and refusing one there would
// throw away every other setting in the file.
func CheckVersionRule(pattern string) error {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return errors.New("版本命名规则不能为空")
	}
	if len(pattern) > maxVersionPatternLen {
		return fmt.Errorf("版本命名规则太长（最多 %d 个字符）", maxVersionPatternLen)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("版本命名规则写法有误: %v", err)
	}
	for _, g := range []struct{ name, what string }{{"app", "产品"}, {"ver", "版本"}, {"build", "构建号"}} {
		if re.SubexpIndex(g.name) < 0 {
			return fmt.Errorf("版本命名规则缺少%s：要有一个名为 %s 的分组，写作 (?P<%s>…)", g.what, g.name, g.name)
		}
	}
	seen := map[string]bool{}
	for _, g := range re.SubexpNames() {
		if g != "" && seen[g] {
			return fmt.Errorf("版本命名规则里有两个分组都叫 %s，浏览器读不了；每个名字只能用一次", g)
		}
		seen[g] = true
	}
	if err := portableRule(pattern); err != nil {
		return err
	}
	plain, alt := asWritten(pattern)
	tree, err := syntax.Parse(plain, syntax.Perl)
	if err != nil {
		return fmt.Errorf("版本命名规则写法有误: %v", err)
	}
	if alt || slowRepeat(tree) {
		return errors.New("版本命名规则里有“重复里面再套重复”的写法，遇到长名字会让浏览器卡住；请改成每段以一个固定的分隔符开头、后面只跟一种重复，例如 (?:\\.[0-9]+)*")
	}
	return nil
}

// asWritten prepares a rule that passed portableRule for slowRepeat. Go's
// parser rewrites (?:a+)+ and a|[ab] into simpler forms that the browser
// does not get, so groups become capturing, which keeps them apart, and a
// repeated group with alternatives is reported here.
func asWritten(p string) (plain string, repeatedAlt bool) {
	var b strings.Builder
	alts := []bool{false} // per open group: does it contain a |
	inClass := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		b.WriteByte(c)
		switch {
		case c == '\\':
			i++
			b.WriteByte(p[i])
		case inClass:
			inClass = c != ']'
		case c == '[':
			inClass = true
		case c == '|':
			alts[len(alts)-1] = true
		case c == '(':
			alts = append(alts, false)
			if strings.HasPrefix(p[i+1:], "?:") {
				i += 2
			}
		case c == ')':
			has := alts[len(alts)-1]
			alts = alts[:len(alts)-1]
			if has {
				alts[len(alts)-1] = true
				if i+1 < len(p) && strings.IndexByte("*+{", p[i+1]) >= 0 {
					repeatedAlt = true
				}
			}
		}
	}
	return b.String(), repeatedAlt
}

// slowRepeat finds a repeated group whose repetitions can be split in more
// than one way, such as (?:[a-z]+-?)+ . Go matches it in linear time, but
// the browser tries every split. A group is safe when it is one character
// wide, or starts with a separator that occurs nowhere else in it and has
// at most one part of varying length.
func slowRepeat(re *syntax.Regexp) bool {
	if re.Op == syntax.OpStar || re.Op == syntax.OpPlus || re.Op == syntax.OpRepeat && (re.Max < 0 || re.Max > 1) {
		sets := charSets(re.Sub[0], nil)
		if !oneChar(re.Sub[0]) && len(sets) > 0 {
			if !startsWithChar(re.Sub[0]) || choices(re.Sub[0]) > 1 {
				return true
			}
			for _, set := range sets[1:] {
				if overlap(sets[0], set) {
					return true
				}
			}
		}
	}
	for _, sub := range re.Sub {
		if slowRepeat(sub) {
			return true
		}
	}
	return false
}

func oneChar(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return true
	case syntax.OpLiteral:
		return len(re.Rune) == 1
	case syntax.OpCapture:
		return oneChar(re.Sub[0])
	}
	return false
}

// startsWithChar reports whether every match begins with the first
// character set that charSets lists.
func startsWithChar(re *syntax.Regexp) bool {
	switch re.Op {
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL, syntax.OpLiteral:
		return true
	case syntax.OpCapture, syntax.OpConcat:
		return startsWithChar(re.Sub[0])
	}
	return false
}

// choices counts the parts of varying length.
func choices(re *syntax.Regexp) int {
	n := 0
	switch re.Op {
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		n = 1
	}
	for _, sub := range re.Sub {
		n += choices(sub)
	}
	return n
}

// charSets lists, in order, the characters each position can match, as
// lo-hi rune pairs.
func charSets(re *syntax.Regexp, out [][]rune) [][]rune {
	switch re.Op {
	case syntax.OpCharClass:
		return append(out, re.Rune)
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return append(out, []rune{0, unicode.MaxRune})
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			set := []rune{r, r}
			if re.Flags&syntax.FoldCase != 0 {
				for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
					set = append(set, f, f)
				}
			}
			out = append(out, set)
		}
		return out
	}
	for _, sub := range re.Sub {
		out = charSets(sub, out)
	}
	return out
}

func overlap(a, b []rune) bool {
	for i := 0; i+1 < len(a); i += 2 {
		for j := 0; j+1 < len(b); j += 2 {
			if a[i] <= b[j+1] && b[j] <= a[i+1] {
				return true
			}
		}
	}
	return false
}

// portableRule refuses syntax that Go accepts but JavaScript reads
// differently or not at all.
func portableRule(p string) error {
	bad := func(s string) error {
		return fmt.Errorf("版本命名规则里的 %s 浏览器不支持，请换一种写法", s)
	}
	inClass := false
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c >= 0xF0: // outside the basic plane: JavaScript sees two characters
			return bad("特殊字符")
		case c == '\\':
			i++ // a trailing backslash did not compile
			n := p[i]
			if n >= '0' && n <= '9' || n >= 'A' && n <= 'Z' || n >= 'a' && n <= 'z' {
				if !strings.ContainsRune("dDwWsSbB", rune(n)) || inClass && (n == 'b' || n == 'B') {
					return bad(`\` + string(n))
				}
			}
		case inClass:
			if c == '[' && i+1 < len(p) && p[i+1] == ':' {
				return bad("[: :]")
			}
			inClass = c != ']'
		case c == '[':
			rest := strings.TrimPrefix(p[i+1:], "^")
			if strings.HasPrefix(rest, "]") {
				return bad("[] 开头的 ]")
			}
			if strings.HasPrefix(rest, "[:") {
				return bad("[: :]")
			}
			inClass = true
		case c == '(' && i+1 < len(p) && p[i+1] == '?':
			rest := p[i+2:]
			if !strings.HasPrefix(rest, ":") && !strings.HasPrefix(rest, "P<") {
				return bad("(?" + rest[:1])
			}
			if name, _, ok := strings.Cut(strings.TrimPrefix(rest, "P<"), ">"); strings.HasPrefix(rest, "P<") && ok && name[0] >= '0' && name[0] <= '9' {
				return bad("数字开头的分组名")
			}
		}
	}
	return nil
}

// ruleCache keeps the compiled form of recently used rules: the home
// page and the search index parse every version name on each update.
var ruleCache = struct {
	sync.RWMutex
	m map[string]*regexp.Regexp
}{m: map[string]*regexp.Regexp{}}

// compileRule returns nil for a rule that does not compile.
func compileRule(pattern string) *regexp.Regexp {
	pattern = strings.TrimSpace(pattern)
	ruleCache.RLock()
	re, ok := ruleCache.m[pattern]
	ruleCache.RUnlock()
	if ok {
		return re
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		re = nil
	}
	ruleCache.Lock()
	if len(ruleCache.m) >= 32 {
		clear(ruleCache.m) // previews of many different rules
	}
	ruleCache.m[pattern] = re
	ruleCache.Unlock()
	return re
}

// ApplyVersionRule re-files the stored snapshots under the current rule
// after it changed (the same work a restart does).
func (s *Store) ApplyVersionRule() {
	if !s.isDegraded() {
		s.ReconcileLegacyChains()
	}
}
