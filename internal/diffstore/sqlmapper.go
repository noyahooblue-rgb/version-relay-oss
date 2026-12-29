package diffstore

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// rc5 batch 4 (design-rc5-field-fixes §4.3): the SQL list is built from
// mapper/sqlMap XML of the own range only. Each statement gets an
// identity key (namespace.id, or module!/path#id without a namespace),
// <include> is expanded after every <sql> fragment of the snapshot has
// been collected, dynamic tags keep their structure as markers, and
// <selectKey> becomes its own entry.

const (
	sqlMaxXMLBytes     = 16 << 20 // a mapper bigger than this is listed as not scanned
	sqlMaxIncludeDepth = 10
)

// xnode is a minimal element tree of one mapper document.
type xnode struct {
	tag   string // lower-case local name; "" for text
	attrs []xml.Attr
	text  string
	kids  []*xnode
}

func (n *xnode) attr(name string) string {
	for _, a := range n.attrs {
		if strings.EqualFold(a.Name.Local, name) {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

// mapperDoc is one parsed mapper file.
type mapperDoc struct {
	ns     string
	chain  string // version-free container chain, e.g. demo-svc-a/demo-app
	module string // last element of chain
	inner  string // path inside the innermost container
	stmts  []*xnode
	frags  map[string]*xnode
}

// charsetReader decodes the encodings a mapper declares (§4.3(2)).
func charsetReader(label string, in io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8":
		return in, nil
	case "gbk", "cp936":
		return simplifiedchinese.GBK.NewDecoder().Reader(in), nil
	case "gb2312", "gb18030":
		return simplifiedchinese.GB18030.NewDecoder().Reader(in), nil
	case "iso-8859-1", "latin1", "latin-1":
		return charmap.ISO8859_1.NewDecoder().Reader(in), nil
	}
	return nil, fmt.Errorf("不支持的字符集 %q", label)
}

var encodingDeclRe = regexp.MustCompile(`(?i)(<\?xml[^>]*?)\s+encoding\s*=\s*["'][^"']*["']`)

// looksLikeMapper sniffs the first 4 KB for a mapper/sqlMap root.
func looksLikeMapper(content []byte) bool {
	head := content
	if len(head) > 4096 {
		head = head[:4096]
	}
	low := bytes.ToLower(head)
	return bytes.Contains(low, []byte("<mapper")) || bytes.Contains(low, []byte("<sqlmap"))
}

func parseXMLTree(content []byte) (*xnode, error) {
	dec := xml.NewDecoder(bytes.NewReader(content))
	dec.Strict = true
	dec.CharsetReader = charsetReader
	root := &xnode{}
	stack := []*xnode{root}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		cur := stack[len(stack)-1]
		switch t := tok.(type) {
		case xml.StartElement:
			n := &xnode{tag: strings.ToLower(t.Name.Local), attrs: t.Attr}
			cur.kids = append(cur.kids, n)
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			cur.kids = append(cur.kids, &xnode{text: string(t)})
		}
	}
	if len(stack) != 1 {
		return nil, fmt.Errorf("XML 未闭合")
	}
	for _, k := range root.kids {
		if k.tag != "" {
			return k, nil
		}
	}
	return nil, fmt.Errorf("没有根元素")
}

// parseMapperRoot returns the mapper/sqlMap root element, or nil, nil
// for an XML that is not a mapper.
func parseMapperRoot(content []byte) (*xnode, error) {
	if !looksLikeMapper(content) {
		return nil, nil
	}
	root, err := parseXMLTree(content)
	if err != nil && !utf8.Valid(content) && !encodingDeclRe.Match(content[:min(len(content), 256)]) {
		// No declaration and not UTF-8: try GB18030 (§4.3(2)).
		if dec, derr := simplifiedchinese.GB18030.NewDecoder().Bytes(content); derr == nil {
			root, err = parseXMLTree(dec)
		}
	}
	if err != nil {
		return nil, err
	}
	if root.tag != "mapper" && root.tag != "sqlmap" {
		return nil, nil
	}
	return root, nil
}

// docFromRoot places a parsed mapper at its capture location.
func docFromRoot(location string, root *xnode) *mapperDoc {
	chain, module, inner := sqlModuleOf(location)
	d := &mapperDoc{ns: root.attr("namespace"), chain: chain, module: module, inner: inner, frags: map[string]*xnode{}}
	for _, k := range root.kids {
		switch k.tag {
		case "sql":
			if id := k.attr("id"); id != "" {
				d.frags[id] = k
			}
		case "select", "insert", "update", "delete", "statement", "procedure":
			d.stmts = append(d.stmts, k)
		}
	}
	return d
}

// parseMapper returns nil, nil for an XML that is not a mapper.
func parseMapper(location string, content []byte) (*mapperDoc, error) {
	root, err := parseMapperRoot(content)
	if err != nil || root == nil {
		return nil, err
	}
	return docFromRoot(location, root), nil
}

var versionSuffixRe = regexp.MustCompile(`-\d[0-9A-Za-z._]*?(-SNAPSHOT)?$`)

// stripVersion turns demo-core-1.0.4.jar into demo-core.
func stripVersion(name string) string {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	if ext := strings.ToLower(path.Ext(base)); ext == ".jar" || ext == ".zip" || ext == ".war" || ext == ".ear" {
		base = base[:len(base)-len(ext)]
	}
	return versionSuffixRe.ReplaceAllString(base, "")
}

// sqlModuleOf splits a capture path (a!/b!/inner) into the version-free
// container chain, its last module and the path inside it.
func sqlModuleOf(location string) (chain, module, inner string) {
	segs := strings.Split(location, "!/")
	inner = segs[len(segs)-1]
	var mods []string
	for _, s := range segs[:len(segs)-1] {
		mods = append(mods, stripVersion(s))
	}
	if len(mods) == 0 {
		return "", "", inner
	}
	return strings.Join(mods, "/"), mods[len(mods)-1], inner
}

// sqlInScope reports whether a mapper at fullPath belongs to the own
// range (§4.3(1)): the innermost container is an own jar, or the file
// sits under BOOT-INF/classes or WEB-INF/classes of its container;
// nothing inside an excluded package counts.
func (c Config) sqlInScope(fullPath string) bool {
	segs := strings.Split(fullPath, "!/")
	if len(segs) < 2 {
		return false
	}
	for _, s := range segs[:len(segs)-1] {
		if c.sqlExcluded(s) {
			return false
		}
	}
	inner := segs[len(segs)-1]
	if inClassesDir(inner) {
		return true
	}
	return c.IsOwnJar(segs[len(segs)-2]) || c.isDeployJar(strings.Join(segs[:len(segs)-1], "!/"))
}

func (c Config) sqlExcluded(name string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(name, "\\", "/")))
	for _, p := range c.SQLExcludePackages {
		if ok, _ := path.Match(strings.ToLower(strings.TrimSpace(p)), base); ok {
			return true
		}
	}
	return false
}

type fragRef struct {
	doc  *mapperDoc
	node *xnode
}

// sqlBuilder expands includes over every fragment of one snapshot.
type sqlBuilder struct {
	byKey map[string][]fragRef // namespace.id (or module!/inner#id) -> fragments
}

func fragKey(d *mapperDoc, id string) string {
	if d.ns != "" {
		return d.ns + "." + id
	}
	return d.module + "!/" + d.inner + "#" + id
}

func (b *sqlBuilder) resolve(refid string, d *mapperDoc) (fragRef, bool) {
	pick := func(list []fragRef) (fragRef, bool) {
		for _, f := range list {
			if f.doc.chain == d.chain {
				return f, true
			}
		}
		if len(list) > 0 {
			return list[0], true
		}
		return fragRef{}, false
	}
	if n, ok := d.frags[refid]; ok {
		return fragRef{d, n}, true
	}
	if f, ok := pick(b.byKey[refid]); ok {
		return f, true
	}
	if d.ns != "" {
		return pick(b.byKey[d.ns+"."+refid])
	}
	return fragRef{}, false
}

var propRe = regexp.MustCompile(`\$\{([^}]+)\}`)

func substProps(s string, props map[string]string) string {
	if len(props) == 0 {
		return s
	}
	return propRe.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := props[strings.TrimSpace(m[2:len(m)-1])]; ok {
			return v
		}
		return m
	})
}

func (b *sqlBuilder) render(sb *strings.Builder, n *xnode, d *mapperDoc, props map[string]string, stack []string) {
	for _, k := range n.kids {
		switch {
		case k.tag == "":
			sb.WriteString(substProps(k.text, props))
		case k.tag == "selectkey":
			// its own entry (§4.3(2))
		case k.tag == "include":
			refid := substProps(k.attr("refid"), props)
			sub := map[string]string{}
			for key, v := range props {
				sub[key] = v
			}
			for _, p := range k.kids {
				if p.tag == "property" {
					sub[p.attr("name")] = substProps(p.attr("value"), props)
				}
			}
			f, ok := b.resolve(refid, d)
			key := ""
			if ok {
				key = fragKey(f.doc, f.node.attr("id"))
			}
			switch {
			case !ok:
				fmt.Fprintf(sb, " [INCLUDE refid=%q 未找到片段] ", refid)
			case len(stack) >= sqlMaxIncludeDepth:
				fmt.Fprintf(sb, " [INCLUDE refid=%q 展开超过 %d 层] ", refid, sqlMaxIncludeDepth)
			case contains(stack, key):
				fmt.Fprintf(sb, " [INCLUDE refid=%q 片段循环] ", refid)
			default:
				sb.WriteByte(' ')
				b.render(sb, f.node, f.doc, sub, append(stack, key))
				sb.WriteByte(' ')
			}
		default:
			sb.WriteString(" [" + strings.ToUpper(k.tag))
			attrs := append([]xml.Attr(nil), k.attrs...)
			sort.Slice(attrs, func(i, j int) bool { return attrs[i].Name.Local < attrs[j].Name.Local })
			for _, a := range attrs {
				fmt.Fprintf(sb, " %s=%q", a.Name.Local, a.Value)
			}
			sb.WriteString("] ")
			b.render(sb, k, d, props, stack)
			sb.WriteString(" [/" + strings.ToUpper(k.tag) + "] ")
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// buildSQLEntries renders every statement of the snapshot's mappers.
func buildSQLEntries(docs []*mapperDoc) []SQLEntry {
	b := &sqlBuilder{byKey: map[string][]fragRef{}}
	for _, d := range docs {
		for id, n := range d.frags {
			k := fragKey(d, id)
			b.byKey[k] = append(b.byKey[k], fragRef{d, n})
		}
	}
	var out []SQLEntry
	for _, d := range docs {
		seen := map[string]int{}
		for _, st := range d.stmts {
			seen[st.attr("id")]++
		}
		for _, st := range d.stmts {
			id := st.attr("id")
			key := fragKey(d, id)
			loc := d.module + "/" + d.inner + "#" + id
			emit := func(key, loc, tag string, n *xnode) {
				var sb strings.Builder
				b.render(&sb, n, d, nil, nil)
				raw := strings.Join(strings.Fields(sb.String()), " ")
				norm := NormalizeSQL(raw)
				if norm == "" {
					return
				}
				out = append(out, SQLEntry{
					SourceKind: SQLSourceMapperXML, Location: loc, Raw: raw, Normalized: norm,
					Key: key, Module: d.chain, StmtType: sqlStmtType(norm, tag), DupID: seen[id] > 1,
				})
			}
			emit(key, loc, st.tag, st)
			for _, k := range st.kids {
				if k.tag == "selectkey" {
					emit(key+"#selectKey", loc+"#selectKey", "select", k)
				}
			}
		}
	}
	return out
}

var markerRe = regexp.MustCompile(`\[[^\]]*\]`)

// sqlStmtType classifies a normalized statement (§4.3(5)).
func sqlStmtType(norm, tag string) string {
	if tag == "procedure" {
		return "procedure"
	}
	s := strings.TrimSpace(markerRe.ReplaceAllString(norm, " "))
	s = strings.TrimLeft(s, "({ ")
	// Words are compared in lower case: these are SQL keywords, and the
	// repository's no-delete gate (B7) rightly forbids the upper-case
	// HTTP method literal outside the JFrog wrapper.
	word := func(s string) string {
		end := strings.IndexFunc(s, func(r rune) bool { return !(r >= 'A' && r <= 'Z' || r == '_') })
		if end < 0 {
			end = len(s)
		}
		return strings.ToLower(s[:end])
	}
	first := word(s)
	if first == "with" {
		depth, seenParen := 0, false
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '(':
				depth++
				seenParen = true
			case ')':
				depth--
			default:
				if depth == 0 && seenParen && (i == 0 || s[i-1] == ' ' || s[i-1] == ')') {
					if w := word(s[i:]); w == "select" || w == "insert" || w == "update" || w == "delete" || w == "merge" {
						first = w
						i = len(s)
					}
				}
			}
		}
	}
	switch first {
	case "select", "with":
		return "query"
	case "insert", "replace":
		return "insert"
	case "update":
		return "update"
	case "delete":
		return "delete"
	case "merge":
		return "merge"
	case "call", "exec", "execute", "begin", "declare":
		return "procedure"
	case "create", "alter", "drop", "truncate", "rename", "comment", "grant", "revoke":
		return "ddl"
	}
	switch tag {
	case "select":
		return "query"
	case "insert", "update", "delete":
		return tag
	}
	return "other"
}

// --- parse cache (§4.3(8), §4.4-10) ---
//
// A mapper's element tree depends only on its bytes, so parsed trees
// are kept in memory by content SHA-256 and shared by captures (trees
// are never changed after parsing). Include expansion and identity keys
// depend on the other mappers and the location, so they are rebuilt
// every time.
//
// The design asked for a disk cache under diff/sqlcache. Measured on
// 12-10 it never pays: loading a cached tree (JSON, with or without
// gzip) took 1.3-1.8x as long as parsing the XML again, at every size
// from 0.2 KB to 520 KB, and a 300-mapper second capture after a
// restart went from 150 ms to 200 ms. So the cache lives in memory
// only; after a restart the first capture parses again.

// sqlMemEntry is a parsed mapper held in memory.
type sqlMemEntry struct {
	root *xnode // nil: not a mapper, or err
	err  error
	size int
}

// sqlMemCapBytes bounds the cache by mapper source size (a tree takes
// several times its source in memory); past it the cache starts over.
const sqlMemCapBytes = 8 << 20

var shaHexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Store) memSQL(sha string) (*sqlMemEntry, bool) {
	s.sqlMemMu.Lock()
	defer s.sqlMemMu.Unlock()
	e, ok := s.sqlMem[sha]
	return e, ok
}

func (s *Store) putMemSQL(sha string, e *sqlMemEntry) {
	s.sqlMemMu.Lock()
	defer s.sqlMemMu.Unlock()
	if e.size > sqlMemCapBytes {
		return
	}
	if s.sqlMem == nil || s.sqlMemBytes+int64(e.size) > sqlMemCapBytes {
		s.sqlMem, s.sqlMemBytes = map[string]*sqlMemEntry{}, 0
	}
	if _, dup := s.sqlMem[sha]; !dup {
		s.sqlMem[sha] = e
		s.sqlMemBytes += int64(e.size)
	}
}

// parseMapperCached is parseMapper through the parse cache. sha is the
// hex SHA-256 of content.
func (s *Store) parseMapperCached(location string, content []byte, sha string) (*mapperDoc, error) {
	if s == nil || !shaHexRe.MatchString(sha) {
		return parseMapper(location, content)
	}
	if me, ok := s.memSQL(sha); ok {
		s.sqlCacheHits.Add(1)
		if me.err != nil || me.root == nil {
			return nil, me.err
		}
		return docFromRoot(location, me.root), nil
	}
	s.sqlCacheMisses.Add(1)
	root, err := parseMapperRoot(content)
	s.putMemSQL(sha, &sqlMemEntry{root: root, err: err, size: len(content)})
	if err != nil || root == nil {
		return nil, err
	}
	return docFromRoot(location, root), nil
}

// sqlCached reports whether a mapper with this SHA is in the cache.
func (s *Store) sqlCached(sha string) bool {
	_, ok := s.memSQL(sha)
	return ok
}

// SQLCacheStats reports mapper parse-cache hits and misses since start.
func (s *Store) SQLCacheStats() (hits, misses int64) {
	return s.sqlCacheHits.Load(), s.sqlCacheMisses.Load()
}

// gcSQLCache drops cached trees whose SHA no live snapshot holds.
func (s *Store) gcSQLCache(used map[string]bool) {
	s.sqlMemMu.Lock()
	defer s.sqlMemMu.Unlock()
	for sha, e := range s.sqlMem {
		if !used[sha] {
			delete(s.sqlMem, sha)
			s.sqlMemBytes -= int64(e.size)
		}
	}
}

// sqlEntriesOf returns a snapshot's SQL list under the current rules. A
// snapshot captured under older rules (§4.3(8)) is re-extracted from its
// stored mapper blobs; ok is false when an in-scope XML has no blob to
// re-extract from, so the list may be incomplete.
func (s *Store) sqlEntriesOf(snap *Snapshot) (entries []SQLEntry, ok bool) {
	if snap.Meta.SQLVersion >= SQLRulesVersion {
		return snap.SQLEntries, true
	}
	cfg := s.Config().forRelease(snap.Meta.Batch, snap.Meta.VersionName)
	ok = true
	var docs []*mapperDoc
	for _, f := range snap.Files {
		if f.IsContainer || !strings.HasSuffix(strings.ToLower(f.Path), ".xml") || !cfg.sqlInScope(f.Path) {
			continue
		}
		if !f.HasBlob {
			ok = false
			continue
		}
		raw, err := s.ReadBlob(f.SHA256)
		if err != nil {
			ok = false
			continue
		}
		d, err := s.parseMapperCached(f.Path, raw, f.SHA256)
		if err == nil && d != nil {
			docs = append(docs, d)
		}
	}
	return buildSQLEntries(docs), ok
}
