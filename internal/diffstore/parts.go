package diffstore

// 0.9.4: a 正式版本 is compared part by part. Each deployed module, each
// configuration file and the database scripts have their own baseline,
// because a release rarely ships all of them. This file sorts the files of
// a snapshot into those parts and gives every file a name that stays the
// same from one release to the next.

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"slices"
	"sort"
	"strings"
)

// Kinds of a part.
const (
	PartModule = "module" // one deployed module
	PartConfig = "config" // one configuration file outside the modules
	PartSQL    = "sql"    // the database scripts, all together
	PartOther  = "other"  // documents and loose files: counted, not compared
)

// partsVersion changes when the rules in this file do.
const partsVersion = "1"

// PartInfo is what the snapshot's metadata keeps of one part, so that a
// release can still be placed after its snapshot file was recycled.
type PartInfo struct {
	Key    string `json:"key"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Dir    string `json:"dir,omitempty"`  // module: the folder its jar lies in
	Sole   bool   `json:"sole,omitempty"` // module: alone in a folder of a package
	Digest string `json:"digest,omitempty"`
	Files  int    `json:"files"`
	// Own: content digest of each of our own jars in a module.
	Own map[string]string `json:"own,omitempty"`
	// Scripts: file name and content digest of each database script.
	Scripts map[string]string `json:"scripts,omitempty"`
}

// partFile is one file of a part under its stable name.
type partFile struct {
	rec   FileRecord
	jar   string // name of our own jar it is in
	build bool   // written by the build, not by a person
	third bool   // a jar that is not ours, compared as a whole
	shut  bool   // a package that was not opened
}

type part struct {
	info  PartInfo
	root  string // path of the jar or folder the module is
	files map[string]partFile
	// pkgs: the module and our own jars in it as whole packages, needed
	// when only one side could be opened.
	pkgs map[string]FileRecord
}

type partSet struct {
	parts  []*part
	byKey  map[string]*part
	shut   []string // packages outside the modules that were not opened
	module map[string]*part
	// xml: which module, and which of our jars in it, an XML file is in.
	xml map[string]xmlHome
}

type xmlHome struct {
	p   *part
	jar string
}

func (ps *partSet) infos() []PartInfo {
	out := make([]PartInfo, 0, len(ps.parts))
	for _, p := range ps.parts {
		out = append(out, p.info)
	}
	return out
}

const versionMark = "{版本}"

// namer strips from file names what changes with every release.
type namer struct {
	pattern string
	version string // the release's own name
	batch   string
	cache   map[string]string
}

// forRelease is the configuration for reading the files of one release,
// whose names may contain the release's own. Not for use by several
// goroutines at once.
func (c Config) forRelease(batch, version string) Config {
	c.names = &namer{pattern: c.VersionPattern, version: version, batch: batch, cache: map[string]string{}}
	return c
}

// unbatch replaces the name of the release's batch wherever it stands by
// itself in s.
func (n *namer) unbatch(s string) string {
	if len(n.batch) < 4 || !hasDigit(n.batch) {
		return s
	}
	alnum := func(b byte) bool { return b >= '0' && b <= '9' || b|0x20 >= 'a' && b|0x20 <= 'z' || b >= 0x80 }
	for i := 0; i+len(n.batch) <= len(s); i++ {
		end := i + len(n.batch)
		if strings.EqualFold(s[i:end], n.batch) && (i == 0 || !alnum(s[i-1])) && (end == len(s) || !alnum(s[end])) {
			s = s[:i] + versionMark + s[end:]
			i += len(versionMark) - 1
		}
	}
	return s
}

func hasDigit(s string) bool { return strings.ContainsAny(s, "0123456789") }

// unversion replaces the release's name, or the end of it, or any other
// name the naming rule reads, at the end of base.
func (n *namer) unversion(base string) string {
	if !hasDigit(base) {
		return base
	}
	if v, ok := n.cache[base]; ok {
		return v
	}
	key := base
	base = n.unbatch(base)
	out := base
	starts := func(s string) []int { // whole name first, then after each separator
		at := []int{0}
		for i := range len(s) {
			if s[i] == '_' || s[i] == '-' {
				at = append(at, i+1)
			}
		}
		return at
	}
	func() {
		for _, i := range starts(n.version) {
			tail := n.version[i:]
			if !hasDigit(tail) {
				continue
			}
			head, ok := strings.CutSuffix(base, tail)
			if ok && (head == "" || strings.HasSuffix(head, "_") || strings.HasSuffix(head, "-")) {
				out = head + versionMark
				return
			}
		}
		at := starts(base)
		for k := len(at) - 1; k >= 0; k-- {
			if !ParseVersionName(n.pattern, base[at[k]:]).Unrecognized {
				out = base[:at[k]] + versionMark
				return
			}
		}
	}()
	n.cache[key] = out
	return out
}

// artifact is the name of a package without version and extension.
func (n *namer) artifact(file string) string {
	base := path.Base(file)
	if isZipExt(base) {
		base = strings.TrimSuffix(base, path.Ext(base))
	}
	base = n.unversion(base)
	base, _ = ParseJarNameVersion(base)
	for {
		short := strings.TrimRight(strings.TrimSuffix(base, versionMark), "-_")
		if short == "" || short == base {
			return base
		}
		base = short
	}
}

// outside is the stable name of a path that lies in no module.
func (n *namer) outside(p string) string {
	segs := strings.Split(p, "!/")
	for i, s := range segs {
		comps := strings.Split(s, "/")
		for j, c := range comps {
			if j == len(comps)-1 {
				ext := path.Ext(c)
				if isZipExt(c) {
					comps[j] = n.artifact(c) + strings.ToLower(ext)
				} else {
					comps[j] = n.unversion(strings.TrimSuffix(c, ext)) + ext
				}
			} else {
				comps[j] = n.unversion(c)
			}
		}
		segs[i] = strings.Join(comps, "/")
	}
	return strings.Join(segs, "!/")
}

// moduleRoot returns the jar or folder around the first BOOT-INF or WEB-INF.
func moduleRoot(p string) (root string, ok bool) {
	for i := 0; i < len(p); {
		rest := p[i:]
		if strings.HasPrefix(rest, "BOOT-INF/") || strings.HasPrefix(rest, "WEB-INF/") {
			return strings.TrimSuffix(strings.TrimSuffix(p[:i], "/"), "!"), true
		}
		k := strings.IndexByte(rest, '/')
		if k < 0 {
			return "", false
		}
		i += k + 1
	}
	return "", false
}

// isBuildInfo: written by the build tool on every run, whether or not
// anything changed.
func isBuildInfo(p string) bool {
	if _, inner, ok := cutLast(p, "!/"); ok {
		p = inner
	}
	base := path.Base(p)
	switch {
	case p == "META-INF/MANIFEST.MF", p == "META-INF/INDEX.LIST", p == "META-INF/build-info.properties",
		strings.HasPrefix(p, "META-INF/maven/"), base == "git.properties", base == "build-info.properties":
		return true
	}
	return strings.HasPrefix(p, "BOOT-INF/") && strings.Count(p, "/") == 1 && strings.HasSuffix(p, ".idx")
}

func isConfigFile(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".yml", ".yaml", ".properties", ".conf", ".cfg", ".ini", ".xml":
		return true
	}
	return false
}

func isSheet(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".xls", ".xlsx", ".csv":
		return true
	}
	return false
}

// parentDir is the folder a file or package lies in, inside its archive.
func parentDir(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return strings.TrimSuffix(p[:i], "!")
}

// splitParts sorts the files of a snapshot into parts under cfg.
func splitParts(cfg Config, snap *Snapshot) *partSet {
	cfg = cfg.forRelease(snap.Meta.Batch, snap.Meta.VersionName)
	n := cfg.names
	opened := map[string]bool{}
	roots := map[string]bool{}
	for _, f := range snap.Files {
		for i := 0; ; {
			k := strings.Index(f.Path[i:], "!/")
			if k < 0 {
				break
			}
			opened[f.Path[:i+k]] = true
			i += k + 2
		}
		if r, ok := moduleRoot(f.Path); ok {
			roots[r] = true
		}
	}
	// under returns the longest known root that p is or lies in.
	under := func(p string) (string, bool) {
		if roots[p] {
			return p, true
		}
		for i := len(p) - 1; i > 0; i-- {
			if p[i] == '/' {
				q := strings.TrimSuffix(p[:i], "!")
				if roots[q] {
					return q, true
				}
			}
		}
		return "", roots[""]
	}
	// A jar that is neither in a module nor a dependency is a module by
	// itself: it was not opened, or holds its classes at the top.
	libDirs := map[string]string{} // folder with a lib in it -> that folder
	for _, f := range snap.Files {
		low := strings.ToLower(f.Path)
		if !strings.HasSuffix(low, ".jar") && !strings.HasSuffix(low, ".war") {
			continue
		}
		if _, in := under(f.Path); in {
			continue
		}
		if !underLib(f.Path) {
			roots[f.Path] = true
		}
	}
	// Dependencies beside a module (demo-order/lib/x.jar) belong to it.
	perDir := map[string][]string{}
	for r := range roots {
		perDir[parentDir(r)] = append(perDir[parentDir(r)], r)
	}
	libOwner := func(p string) (root, rel string, ok bool) {
		i := strings.LastIndex(p, "!/")
		tail, off := p, 0
		if i >= 0 {
			tail, off = p[i+2:], i+2
		}
		k := 0
		if !strings.HasPrefix(tail, "lib/") {
			if k = strings.Index(tail, "/lib/"); k < 0 {
				return "", "", false
			}
			k++
		}
		dir := strings.TrimSuffix(strings.TrimSuffix(p[:off+k], "/"), "!")
		rel = p[off+k:]
		if rs := perDir[dir]; len(rs) == 1 {
			return rs[0], rel, true
		}
		key := dir + "/lib"
		libDirs[key] = dir
		return key, strings.TrimPrefix(rel, "lib/"), true
	}

	ps := &partSet{byKey: map[string]*part{}, module: map[string]*part{}, xml: map[string]xmlHome{}}
	module := func(root string) *part {
		if p := ps.module[root]; p != nil {
			return p
		}
		p := &part{root: root, files: map[string]partFile{}, pkgs: map[string]FileRecord{}}
		p.info = PartInfo{Kind: PartModule, Name: n.artifact(root), Dir: n.outside(parentDir(root))}
		if root == "" {
			p.info.Name = "版本根目录"
		}
		if dir, ok := libDirs[root]; ok {
			p.info.Name = strings.TrimPrefix(n.artifact(dir)+"/lib", "./")
		}
		ps.module[root] = p
		ps.parts = append(ps.parts, p)
		return p
	}

	type member struct {
		mod *part
		rel string
		rec FileRecord
	}
	var members []member
	var loose []FileRecord
	configDirs := map[string]bool{}
	for _, f := range snap.Files {
		if root, in := under(f.Path); in {
			rel := ""
			if len(f.Path) > len(root) {
				rel = strings.TrimPrefix(strings.TrimPrefix(f.Path[len(root):], "!"), "/")
			}
			if root == "" {
				rel = f.Path
			}
			members = append(members, member{module(root), rel, f})
			continue
		}
		if head, _, _ := strings.Cut(libTail(f.Path), "!/"); underLib(head) && strings.HasSuffix(strings.ToLower(head), ".jar") {
			full := f.Path[:len(f.Path)-len(libTail(f.Path))]
			if root, rel, ok := libOwner(full + head); ok {
				members = append(members, member{module(root), rel + strings.TrimPrefix(libTail(f.Path), head), f})
				continue
			}
		}
		loose = append(loose, f)
		if isConfigFile(f.Path) {
			configDirs[parentDir(f.Path)] = true
		}
	}

	// How many jars of one name a module has: with two, the names keep
	// their versions.
	dup := map[string]int{}
	seg0 := func(rel string) string { h, _, _ := strings.Cut(rel, "!/"); return h }
	for _, m := range members {
		if m.rel == seg0(m.rel) && isZipExt(m.rel) {
			dup[m.mod.root+"\x00"+path.Dir(m.rel)+"/"+n.artifact(m.rel)]++
		}
	}
	for _, m := range members {
		pf := partFile{rec: m.rec}
		rel, head := m.rel, seg0(m.rel)
		if rel == "" { // the module's own package
			m.mod.pkgs[""] = m.rec
			if opened[m.rec.Path] {
				continue
			}
			pf.shut = true
			m.mod.files[""] = pf
			continue
		}
		_, only := libDirs[m.mod.root]
		if strings.HasSuffix(strings.ToLower(head), ".jar") && (only || underLib(head)) {
			if !cfg.IsOwnJar(head) {
				if head == rel { // the jar counts as a whole
					pf.third = true
					m.mod.files[rel] = pf
				}
				continue
			}
			name := n.artifact(head)
			if dup[m.mod.root+"\x00"+path.Dir(head)+"/"+name] < 2 {
				rel = path.Join(path.Dir(head), name+".jar") + rel[len(head):]
			}
			pf.jar = name
			if head == m.rel {
				m.mod.pkgs[rel] = m.rec
			}
		}
		if m.rec.IsContainer {
			if opened[m.rec.Path] {
				continue // what is in it counts
			}
			pf.shut = true
		}
		pf.build = isBuildInfo(rel)
		m.mod.files[rel] = pf
		if strings.HasSuffix(strings.ToLower(rel), ".xml") {
			ps.xml[m.rec.Path] = xmlHome{m.mod, pf.jar}
		}
	}

	// Names of the modules: two of one name are told apart by their folder.
	names := map[string]int{}
	inDir := map[string]int{}
	for _, p := range ps.parts {
		names[strings.ToLower(p.info.Name)]++
		inDir[parentDir(p.root)]++
	}
	for _, p := range ps.parts {
		if names[strings.ToLower(p.info.Name)] > 1 {
			p.info.Name = strings.TrimPrefix(p.info.Dir+"/", "/") + p.info.Name
		}
		p.info.Key = PartModule + ":" + strings.ToLower(p.info.Name)
		dir := parentDir(p.root)
		_, inner, ok := cutLast(dir, "!/")
		p.info.Sole = ok && inner != "" && inDir[dir] == 1
	}

	// Everything outside the modules.
	other := &part{info: PartInfo{Key: PartOther, Kind: PartOther, Name: "文档和单独文件"}, files: map[string]partFile{}}
	scripts := &part{info: PartInfo{Key: PartSQL, Kind: PartSQL, Name: "数据库脚本", Scripts: map[string]string{}}, files: map[string]partFile{}}
	cfgNames := map[string]int{}
	isCfg := func(f FileRecord) bool {
		return !f.IsContainer && (isConfigFile(f.Path) || isSheet(f.Path) && configDirs[parentDir(f.Path)])
	}
	for _, f := range loose {
		if isCfg(f) {
			cfgNames[n.outside(f.Path)]++
		}
	}
	for _, f := range loose {
		switch {
		case f.IsContainer && opened[f.Path]:
		case f.IsContainer:
			ps.shut = append(ps.shut, f.Path)
			other.files[f.Path] = partFile{rec: f, shut: true}
		case strings.EqualFold(path.Ext(f.Path), ".sql"):
			scripts.files[f.Path] = partFile{rec: f}
			name := path.Base(f.Path)
			for i := 2; scripts.info.Scripts[name] != "" && scripts.info.Scripts[name] != contentToken(f); i++ {
				name = f.Path // two scripts of one name: told apart by the path
			}
			scripts.info.Scripts[name] = contentToken(f)
		case isCfg(f):
			name := n.outside(f.Path)
			if cfgNames[name] > 1 {
				name = f.Path
			}
			p := &part{info: PartInfo{Key: PartConfig + ":" + name, Kind: PartConfig, Name: name}, files: map[string]partFile{"": {rec: f}}}
			ps.parts = append(ps.parts, p)
		default:
			other.files[f.Path] = partFile{rec: f}
		}
	}
	for _, p := range []*part{scripts, other} {
		if len(p.files) > 0 {
			ps.parts = append(ps.parts, p)
		}
	}
	order := map[string]int{PartModule: 0, PartConfig: 1, PartSQL: 2, PartOther: 3}
	sort.SliceStable(ps.parts, func(i, j int) bool {
		a, b := ps.parts[i].info, ps.parts[j].info
		if a.Kind != b.Kind {
			return order[a.Kind] < order[b.Kind]
		}
		return a.Key < b.Key
	})
	for _, p := range ps.parts {
		p.seal()
		ps.byKey[p.info.Key] = p
	}
	return ps
}

// libTail is the part of a path from the last archive that is not itself
// inside a lib folder on.
func libTail(p string) string {
	segs := strings.Split(p, "!/")
	for i, s := range segs {
		if i < len(segs)-1 && !underLib(s) {
			continue
		}
		return strings.Join(segs[i:], "!/")
	}
	return p
}

// contentToken stands for the content of a file. Tokens of files read from
// the archive's directory only and of files read in full do not compare.
func contentToken(f FileRecord) string {
	t := f.SHA256
	if !f.CDOnly && len(t) > 16 {
		t = t[:16]
	}
	return t
}

func comparableTokens(a, b string) bool {
	return strings.Contains(a, "crc32:") == strings.Contains(b, "crc32:")
}

// seal fills in the counts and digests.
func (p *part) seal() {
	rels := make([]string, 0, len(p.files))
	for rel, f := range p.files {
		if !f.build {
			rels = append(rels, rel)
		}
	}
	slices.Sort(rels)
	p.info.Files = len(rels)
	all := sha256.New()
	jars := map[string][]string{}
	partial := map[string]bool{}
	add := func(rel string, f partFile, base string) string {
		if f.third { // the version is in the name
			_, v := ParseJarNameVersion(rel)
			base += "@" + v
		}
		return base + "\x00" + contentToken(f.rec) + "\n"
	}
	for _, rel := range rels {
		f := p.files[rel]
		all.Write([]byte(add(rel, f, rel)))
		partial[""] = partial[""] || f.rec.CDOnly
		if f.jar != "" {
			_, inner, _ := strings.Cut(rel, "!/")
			jars[f.jar] = append(jars[f.jar], add(rel, f, inner))
			partial[f.jar] = partial[f.jar] || f.rec.CDOnly
		}
	}
	sum := func(name string, b []byte) string {
		s := hex.EncodeToString(b)[:16]
		if partial[name] {
			return "crc32:" + s
		}
		return s
	}
	p.info.Digest = sum("", all.Sum(nil))
	if p.info.Kind == PartModule && len(jars) > 0 {
		p.info.Own = map[string]string{}
		for name, list := range jars {
			h := sha256.Sum256([]byte(strings.Join(list, "")))
			p.info.Own[strings.ToLower(name)] = sum(name, h[:])
		}
	}
}

// findPart returns the entry of list that is the same part as p.
func findPart(list []PartInfo, p PartInfo) (PartInfo, bool) {
	for _, q := range list {
		if q.Key == p.Key {
			return q, true
		}
	}
	if p.Kind != PartModule {
		return PartInfo{}, false
	}
	// One release had two modules of this name, the other has one: the
	// folder tells which.
	for _, q := range list {
		if q.Kind == PartModule && q.Dir == p.Dir && strings.EqualFold(path.Base(q.Name), path.Base(p.Name)) {
			return q, true
		}
	}
	// Something in the jar's name changes that no rule knows. Each module
	// has its folder in the package, named like the module.
	like := func(m PartInfo) bool {
		name, dir := strings.ToLower(path.Base(m.Name)), strings.ToLower(path.Base(m.Dir))
		return strings.Contains(name, dir) || strings.Contains(dir, name)
	}
	for _, q := range list {
		if q.Sole && p.Sole && q.Dir == p.Dir && like(p) && like(q) {
			return q, true
		}
	}
	return PartInfo{}, false
}

// partsRules names the settings a PartInfo was made under.
func (c Config) partsRules() string { return partsVersion + ":" + c.RulesHash()[:12] }
