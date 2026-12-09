package jfrog

// Target path model, template validation/expansion and the
// jfrog-targets.json settings store (plan-0.7.0 §2, §3.1, stage 1c).
//
// The JFrog path-segment character set lives here ONCE for the Go
// side (§2.3 rule 7): every segment that enters a JFrog path —
// template literals, expanded segments, subfolder names, manifest
// relative-path segments — is checked against store.ValidateSegment
// PLUS this set.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"version-relay/internal/atomicfile"
	"version-relay/internal/hashman"
	"version-relay/internal/store"
)

// JFrogForbiddenChars is the single Go-side definition of the extra
// characters rejected in a TARGET-PREFIX segment (§2.3 rule 7), on top
// of store.ValidateSegment: ; % # { } ( ) [ ] and space. It applies to
// the segments that form the upload target prefix: template literals,
// expanded {批次}/{类型} values and subfolder names.
//
// JFrogFileForbiddenChars is the relaxed set for FILE-NAME segments
// (the segments below the subfolder name, inside a subfolder). Real
// payload files legitimately carry spaces and parentheses
// ("setup (1).exe", "report v2.pdf"), so those two are allowed there;
// % # { } [ ] stay rejected (disposition, N2: layered
// character set — prefix segments strict, file-name segments relaxed).
const JFrogForbiddenChars = ";%#{}()[] "
const JFrogFileForbiddenChars = ";%#{}[]"

// checkJFrogChars validates one segment against store.ValidateSegment,
// the Unicode format/control ban and the given extra forbidden set.
func checkJFrogChars(seg, forbidden string) error {
	if err := store.ValidateSegment(seg); err != nil {
		return err
	}
	for _, r := range seg {
		// Cc in full (incl. C1 0x80–0x9F, which store.ValidateSegment's
		// <0x20/0x7F check misses), Cf (zero-width, BOM U+FEFF, bidi
		// controls, soft hyphen, …) and the line/paragraph separators
		// are rejected in every JFrog-bound segment: they are invisible
		// or reordering, so a name that "looks" equal could land at a
		// different target (G2 / N2 list).
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("路径段 %q 含不可见的控制/格式字符 U+%04X", seg, r)
		}
		if strings.ContainsRune(forbidden, r) {
			return fmt.Errorf("路径段 %q 含 JFrog 路径不允许的字符 %q", seg, string(r))
		}
	}
	return nil
}

// ValidateJFrogSegment checks one TARGET-PREFIX segment (strict set).
func ValidateJFrogSegment(seg string) error {
	return checkJFrogChars(seg, JFrogForbiddenChars)
}

// ValidateJFrogFileSegment checks one FILE-NAME segment below the
// subfolder name (relaxed set: spaces and parentheses allowed).
func ValidateJFrogFileSegment(seg string) error {
	return checkJFrogChars(seg, JFrogFileForbiddenChars)
}

// validateManifestStructure checks the structural rules of §4.2
// that reject the whole plan/Start regardless of which segment they
// hit: empty path, leading /, backslash, empty segment, .. segment.
func validateManifestStructure(rel string) error {
	if rel == "" {
		return fmt.Errorf("清单条目不合法：路径为空")
	}
	if strings.HasPrefix(rel, "/") {
		return fmt.Errorf("清单条目 %q 不合法：不允许以 / 开头", rel)
	}
	if strings.Contains(rel, "\\") {
		return fmt.Errorf("清单条目 %q 不合法：不允许反斜杠", rel)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" {
			return fmt.Errorf("清单条目 %q 不合法：含空路径段", rel)
		}
		if seg == ".." {
			return fmt.Errorf("清单条目 %q 不合法：含 .. 路径段", rel)
		}
	}
	return nil
}

// validateManifestRel validates one manifest relative path (§4.2):
// no leading /, no .. segment, no empty segment, no backslash. The
// character set is LAYERED (N2): the first segment — the
// subfolder name, which becomes a target-prefix segment — uses the
// strict set; deeper segments are file-name segments and use the
// relaxed set (spaces and parentheses allowed). The error always
// names the offending entry.
func validateManifestRel(rel string) error {
	if rel == "" {
		return fmt.Errorf("清单条目不合法：路径为空")
	}
	if strings.HasPrefix(rel, "/") {
		return fmt.Errorf("清单条目 %q 不合法：不允许以 / 开头", rel)
	}
	if strings.Contains(rel, "\\") {
		return fmt.Errorf("清单条目 %q 不合法：不允许反斜杠", rel)
	}
	for i, seg := range strings.Split(rel, "/") {
		if seg == "" {
			return fmt.Errorf("清单条目 %q 不合法：含空路径段", rel)
		}
		if seg == ".." {
			return fmt.Errorf("清单条目 %q 不合法：含 .. 路径段", rel)
		}
		var err error
		if i == 0 {
			err = ValidateJFrogSegment(seg)
		} else {
			err = ValidateJFrogFileSegment(seg)
		}
		if err != nil {
			return fmt.Errorf("清单条目 %q 不合法：%v", rel, err)
		}
	}
	return nil
}

// versionNamePlaceholderMsg is the §2.3 rule 4 verbatim text.
const versionNamePlaceholderMsg = "路径里不能再写 {版本号}：版本文件夹名会自动追加为目标路径的最后一层（例如 V1.2.0A/），请把路径写到类型层为止。"

var knownPlaceholders = []string{"{批次}", "{类型}"}

// scanPlaceholders validates the brace usage of a template and
// returns the placeholder names found (without braces).
func scanPlaceholders(tmpl string) ([]string, error) {
	var found []string
	for i := 0; i < len(tmpl); {
		switch tmpl[i] {
		case '{':
			j := strings.IndexByte(tmpl[i:], '}')
			if j < 0 {
				return nil, fmt.Errorf("模板含未闭合的花括号：%q", tmpl)
			}
			name := tmpl[i+1 : i+j]
			if name == "" {
				return nil, fmt.Errorf("模板含空占位符 {}，可用占位符只有 {批次}、{类型}")
			}
			if name == "版本号" {
				return nil, fmt.Errorf("%s", versionNamePlaceholderMsg)
			}
			if name != "批次" && name != "类型" {
				return nil, fmt.Errorf("模板含未知占位符 {%s}，可用占位符只有 {批次}、{类型}", name)
			}
			found = append(found, name)
			i += j + 1
		case '}':
			return nil, fmt.Errorf("模板含未配对的 }：%q", tmpl)
		default:
			i++
		}
	}
	return found, nil
}

// ValidateTemplate validates a target template body (§2.3 rules 1–7).
func ValidateTemplate(tmpl string) error {
	if tmpl == "" {
		return fmt.Errorf("模板不能为空")
	}
	if strings.HasPrefix(tmpl, "/") {
		return fmt.Errorf("模板不能以 / 开头：%q", tmpl)
	}
	if strings.Contains(tmpl, "\\") {
		return fmt.Errorf("模板不能含反斜杠：%q", tmpl)
	}
	for _, r := range tmpl {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("模板含控制字符（含格式字符）：%q", tmpl)
		}
	}
	if _, err := scanPlaceholders(tmpl); err != nil {
		return err
	}
	body := strings.TrimSuffix(tmpl, "/")
	if body == "" {
		return fmt.Errorf("模板不能为空")
	}
	for _, seg := range strings.Split(body, "/") {
		if seg == "" {
			return fmt.Errorf("模板含空路径段：%q", tmpl)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("模板含不允许的路径段 %q", seg)
		}
		// Literal part of the segment (placeholders removed) must
		// pass the segment rules; a pure-placeholder segment has no
		// literal part to check.
		lit := strings.ReplaceAll(seg, "{批次}", "")
		lit = strings.ReplaceAll(lit, "{类型}", "")
		if lit == "" {
			continue
		}
		if strings.ContainsAny(lit, "{}") {
			return fmt.Errorf("模板路径段 %q 含不合法的花括号用法", seg)
		}
		// Validate the literal part as its own segment; a mixed
		// segment like "batch-{批次}" checks "batch-".
		if err := ValidateJFrogSegment(lit); err != nil {
			return fmt.Errorf("模板路径段 %q 不合法：%v", seg, err)
		}
	}
	return nil
}

// Expand expands a template with the batch (segment 2) and kind
// (segment 3) of a version directory and re-validates every expanded
// segment (§2.3 rules 8). The result is the base prefix, normalized
// to end with exactly one "/".
func Expand(tmpl, batch, kind string) (string, error) {
	if err := ValidateTemplate(tmpl); err != nil {
		return "", err
	}
	out := strings.ReplaceAll(tmpl, "{批次}", batch)
	out = strings.ReplaceAll(out, "{类型}", kind)
	out = strings.TrimSuffix(out, "/")
	if out == "" {
		return "", fmt.Errorf("模板展开结果为空")
	}
	for _, seg := range strings.Split(out, "/") {
		if err := ValidateJFrogSegment(seg); err != nil {
			return "", fmt.Errorf("模板展开后的路径段不合法：%v", err)
		}
	}
	return out + "/", nil
}

// ---------- manifest grouping (§4.2) ----------

// SubfolderGroup is one manifest group: all manifest entries whose
// first segment is Name.
type SubfolderGroup struct {
	Name       string
	Files      []hashman.Pair // full manifest pairs (Rel = version-relative)
	InnerRels  []string       // Rel with the first segment stripped
	TotalBytes int64
}

// groupManifest validates every manifest relative path first, then
// groups by first segment. Root-level entries (no "/") are counted,
// never grouped.
//
// Validation split (§4.2 vs §4.3): structural invalidity (leading /,
// backslash, empty or .. segments) and any invalid DEEPER segment
// reject the whole plan/Start, naming the entry (§4.2). An invalid
// FIRST segment is different: that segment IS the subfolder name,
// and §4.3 handles it by marking the group invalid/unselectable in
// the plan instead of sinking the whole version — so it is grouped
// here and judged by folderValidity (layerplan.go).
func groupManifest(pairs []hashman.Pair, sizes map[string]int64) (groups []SubfolderGroup, rootCount int, rootBytes int64, err error) {
	if err := validateManifestGrouping(pairs); err != nil {
		return nil, 0, 0, err
	}
	byName := map[string]*SubfolderGroup{}
	for _, p := range pairs {
		idx := strings.Index(p.Rel, "/")
		if idx < 0 {
			rootCount++
			rootBytes += sizes[p.Rel]
			continue
		}
		name := p.Rel[:idx]
		g, ok := byName[name]
		if !ok {
			g = &SubfolderGroup{Name: name}
			byName[name] = g
		}
		g.Files = append(g.Files, p)
		g.InnerRels = append(g.InnerRels, p.Rel[idx+1:])
		g.TotalBytes += sizes[p.Rel]
	}
	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		groups = append(groups, *byName[n])
	}
	return groups, rootCount, rootBytes, nil
}

// validateManifestGrouping is the pipeline-wide manifest gate:
// structure + deeper segments (§4.2), with first segments deferred
// to §4.3 subfolder validity.
func validateManifestGrouping(pairs []hashman.Pair) error {
	for _, p := range pairs {
		if err := validateManifestStructure(p.Rel); err != nil {
			return err
		}
		segs := strings.Split(p.Rel, "/")
		for _, seg := range segs[1:] {
			// Deeper segments are file-name segments: relaxed set
			// (spaces/parentheses allowed), N2.
			if err := ValidateJFrogFileSegment(seg); err != nil {
				return fmt.Errorf("清单条目 %q 不合法：%v", p.Rel, err)
			}
		}
	}
	return nil
}

// ---------- target lock normalization (§4.6, blocking item 1) ----------

// NormalizeTargetPrefix is the ONE normalization used for target-lock
// keys, lock registration/lookup and target concatenation: Unicode
// NFC + case folding + trailing-slash normalization (exactly one
// trailing "/").
func NormalizeTargetPrefix(p string) string {
	p = norm.NFC.String(p)
	p = strings.ToLower(p)
	p = strings.TrimRight(p, "/")
	return p + "/"
}

// prefixesConflict reports whether two normalized prefixes overlap:
// equal, or one is a prefix of the other (§4.6 prefix containment).
func prefixesConflict(a, b string) bool {
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// ---------- TargetStore (§3.1) ----------

const targetsSchemaVersion = 1

// Targets is the persisted jfrog-targets.json document.
type Targets struct {
	SchemaVersion  int       `json:"schema_version"`
	Revision       int       `json:"revision"`
	Default        string    `json:"default"`
	FormalOverride string    `json:"formal_override"`
	FuncOverride   string    `json:"func_override"`
	UpdatedBy      string    `json:"updated_by,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
	UpdatedVia     string    `json:"updated_via,omitempty"`
}

// EffectiveTemplate picks the override for the version kind
// (segment 3), falling back to the default (§2.1).
func (t Targets) EffectiveTemplate(kind string) string {
	switch kind {
	case "正式版本":
		if t.FormalOverride != "" {
			return t.FormalOverride
		}
	case "功能版本":
		if t.FuncOverride != "" {
			return t.FuncOverride
		}
	}
	return t.Default
}

// TargetStore persists Targets in <data_dir>/jfrog-targets.json,
// following the users.Store pattern: mutex + 0600 temp file +
// atomicfile.Replace, plus a cross-process file lock with a revision
// check on writes (§3.1, blocking item 4).
type TargetStore struct {
	path string
	repo string // config repo_name: factory-default source + enable switch

	mu sync.Mutex
}

// NewTargetStore creates a store handle. dataDir is the service data
// dir; repo is the configured jfrog.repo_name.
func NewTargetStore(dataDir, repo string) *TargetStore {
	return &TargetStore{path: filepath.Join(dataDir, "jfrog-targets.json"), repo: repo}
}

// Path returns the settings file path.
func (s *TargetStore) Path() string { return s.path }

// factoryDefault synthesizes the out-of-factory view used when the
// file does not exist yet (§3.1: read side synthesizes, never writes).
func (s *TargetStore) factoryDefault() Targets {
	d := ""
	if s.repo != "" {
		d = s.repo + "/"
	}
	return Targets{
		SchemaVersion: targetsSchemaVersion,
		Default:       d,
		UpdatedBy:     "出厂默认（未修改）",
	}
}

// Get returns the current targets, synthesizing the factory default
// when the file is absent.
func (s *TargetStore) Get() (Targets, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *TargetStore) loadLocked() (Targets, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return s.factoryDefault(), nil
		}
		return Targets{}, fmt.Errorf("读取 JFrog 目标设置文件失败: %w", err)
	}
	var t Targets
	if err := json.Unmarshal(data, &t); err != nil {
		return Targets{}, fmt.Errorf("解析 JFrog 目标设置文件失败: %w", err)
	}
	return t, nil
}

// settingsLockTimeout bounds how long a settings writer waits for
// the cross-process lock before FAILING (item ④: the
// second concurrent writer fails; it does not silently queue and
// then overwrite — and if it does get the lock after the first
// writer finished, the in-lock revision check still refuses it).
// A variable so tests can shrink it.
var settingsLockTimeout = 5 * time.Second

// lockFile takes the OS-level exclusive file lock next to the
// settings file (§3.1, item ④): flock on unix,
// LockFileEx on Windows — see filelock_*.go. The previous
// create-if-absent flag scheme (with a 30s stale-break heuristic)
// is replaced: an OS lock dies with its holder, so there is no
// stale state to guess about.
func (s *TargetStore) lockFile() (func(), error) {
	return acquireFileLock(s.path+".lock", settingsLockTimeout)
}

// FactoryDefaultTemplate returns the synthesized factory-default
// default template (repo_name + "/"), for `jfrog-target clear
// default` (§3.3: clearing the default returns to factory default).
func (s *TargetStore) FactoryDefaultTemplate() string {
	return s.factoryDefault().Default
}

// Save writes new template values under the cross-process lock: it
// re-reads the file inside the lock, refuses when the on-disk
// revision differs from baseRevision (another writer got there
// first) or when the file's schema_version is newer than this
// program knows, then writes with revision+1 (§3.1).
//
// The second return value is that in-lock predecessor ("previous"):
// the exact on-disk state this save replaced, read under the same
// lock that performed the revision check. Callers MUST build the
// §3.4 audit change list from it, not from a snapshot they read
// before the call — a pre-read snapshot can be one writer behind,
// which would put a wrong "old value" into the audit log
// (check point ④: 审计旧值在锁内读取; wrap-up item, see
// TestR2SaveReturnsInLockPrevious).
func (s *TargetStore) Save(next Targets, baseRevision int, updatedBy, updatedVia string) (saved, previous Targets, err error) {
	// Validate every template that would be stored.
	if err := ValidateTemplate(next.Default); err != nil {
		return Targets{}, Targets{}, fmt.Errorf("默认模板不合法：%w", err)
	}
	if next.FormalOverride != "" {
		if err := ValidateTemplate(next.FormalOverride); err != nil {
			return Targets{}, Targets{}, fmt.Errorf("正式版本覆盖模板不合法：%w", err)
		}
	}
	if next.FuncOverride != "" {
		if err := ValidateTemplate(next.FuncOverride); err != nil {
			return Targets{}, Targets{}, fmt.Errorf("功能版本覆盖模板不合法：%w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockFile()
	if err != nil {
		return Targets{}, Targets{}, err
	}
	defer unlock()
	cur, err := s.loadLocked()
	if err != nil {
		return Targets{}, Targets{}, err
	}
	if cur.SchemaVersion > targetsSchemaVersion {
		return Targets{}, Targets{}, fmt.Errorf("设置文件 schema_version=%d 高于本程序认识的版本 %d，拒绝写入，请先升级程序", cur.SchemaVersion, targetsSchemaVersion)
	}
	if cur.Revision != baseRevision {
		return Targets{}, Targets{}, fmt.Errorf("设置已被他人修改（当前 revision=%d，本次基于 %d），请重新读取后再保存", cur.Revision, baseRevision)
	}
	next.SchemaVersion = targetsSchemaVersion
	next.Revision = cur.Revision + 1
	next.UpdatedBy = updatedBy
	next.UpdatedAt = time.Now()
	next.UpdatedVia = updatedVia
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return Targets{}, Targets{}, err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return Targets{}, Targets{}, fmt.Errorf("写 JFrog 目标设置文件失败: %w", err)
	}
	if err := atomicfile.Replace(tmp, s.path); err != nil {
		return Targets{}, Targets{}, fmt.Errorf("替换 JFrog 目标设置文件失败: %w", err)
	}
	return next, cur, nil
}

// ---------- plan digest (§4.5 anti-drift, re-based on the layer manifest in 0.8.0) ----------

// planDigest computes the §4.4 digest over: the effective template
// text, the settings REVISION it was read at (item ②:
// any settings save — even one that re-saves identical text — moves
// the revision and therefore invalidates outstanding plans), the
// expanded base prefix, the sealed-manifest hash (the seal摘要) and
// the grouping fingerprint (per group name/count/bytes; each group's
// target prefix is base+name+"/", so per-subfolder targets are
// covered). It contains NO timestamp: two plans computed over
// unchanged inputs are identical.
func planDigest(tmpl string, revision int, base string, groups []SubfolderGroup, manifestHash string) string {
	var b strings.Builder
	b.WriteString(tmpl)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "rev=%d\n", revision)
	b.WriteString(base)
	b.WriteByte('\n')
	b.WriteString(manifestHash)
	b.WriteByte('\n')
	for _, g := range groups {
		fmt.Fprintf(&b, "%s\x00%d\x00%d\n", g.Name, len(g.Files), g.TotalBytes)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// manifestHashOf hashes the authenticated manifest body.
func manifestHashOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// hasNonASCII reports whether s contains any non-ASCII rune.
func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > utf8.RuneSelf-1 {
			return true
		}
	}
	return false
}

var _ = unicode.MaxASCII
