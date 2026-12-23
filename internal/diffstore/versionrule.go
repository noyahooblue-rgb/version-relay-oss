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
	"strings"
	"sync"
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
	return portableRule(pattern)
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
