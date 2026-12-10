package diffstore

import (
	"bytes"
	"encoding/xml"
	"io"
	"sort"
	"strings"
)

// SQLSourceKind identifies where a SQL statement was extracted from (N9-06).
const (
	SQLSourceFile      = "sql_file"
	SQLSourceMapperXML = "mapper_xml"
	SQLSourceClass     = "class_const"
)

// SQLEntry represents a single extracted SQL statement from a snapshot.
type SQLEntry struct {
	SourceKind string `json:"source_kind"` // sql_file | mapper_xml | class_const
	Location   string `json:"location"`    // file path, xml#id, or class path
	Raw        string `json:"raw"`
	Normalized string `json:"normalized"`
	// rc5 §4.3 (sql_version 3)
	Key      string `json:"key,omitempty"`       // statement identity: namespace.id, or module!/path#id
	Module   string `json:"module,omitempty"`    // version-free container chain, e.g. demo-svc-a/demo-app
	StmtType string `json:"stmt_type,omitempty"` // query|insert|update|delete|merge|procedure|ddl|other
	DupID    bool   `json:"dup_id,omitempty"`    // the same id twice in one mapper
}

// SQLChange represents one added, modified, or deleted SQL statement in a diff report.
type SQLChange struct {
	ChangeType string `json:"change_type"` // added | modified | deleted
	SourceKind string `json:"source_kind"` // sql_file | mapper_xml | class_const
	Location   string `json:"location"`
	Before     string `json:"before,omitempty"`
	After      string `json:"after,omitempty"`
	// rc5 §4.3(6)
	Key      string   `json:"key,omitempty"`
	StmtType string   `json:"stmt_type,omitempty"`
	Modules  []string `json:"modules,omitempty"` // module chains the change appears in
	DupID    bool     `json:"dup_id,omitempty"`
}

// SQLModule is one module holding mapper statements (§4.3(7)).
type SQLModule struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// SQLSkip is a file or package the SQL scan could not cover (§4.3(2)).
type SQLSkip struct {
	Location string `json:"location"`
	Reason   string `json:"reason"`
}

// NormalizeSQL canonicalizes a statement for comparison (rc5 §4.3(4)):
// comments go except Oracle hints (/*+ ... */), whitespace outside
// quotes collapses to one space, a trailing semicolon goes, and case is
// unified only outside quotes and #{...}/${...} placeholders, so a
// changed literal still counts as a change.
func NormalizeSQL(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	space := func() {
		if out.Len() > 0 {
			if b := out.String(); b[len(b)-1] != ' ' {
				out.WriteByte(' ')
			}
		}
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(raw) && raw[j] != c {
				j++
			}
			if j < len(raw) {
				j++
			}
			out.WriteString(raw[i:j])
			i = j - 1
		case (c == '#' || c == '$') && i+1 < len(raw) && raw[i+1] == '{':
			j := strings.IndexByte(raw[i:], '}')
			if j < 0 {
				j = len(raw) - i - 1
			}
			out.WriteString(raw[i : i+j+1])
			i += j
		case c == '-' && i+1 < len(raw) && raw[i+1] == '-':
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			space()
		case c == '/' && i+1 < len(raw) && raw[i+1] == '*':
			j := strings.Index(raw[i+2:], "*/")
			end := len(raw)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			if i+2 < len(raw) && raw[i+2] == '+' {
				space()
				out.WriteString(strings.ToUpper(strings.Join(strings.Fields(raw[i:end]), " ")))
				space()
			} else {
				space()
			}
			i = end - 1
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			space()
		default:
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			out.WriteByte(c)
		}
	}
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(out.String()), ";"))
}

func stripSQLComments(s string) string {
	var out strings.Builder
	out.Grow(len(s))
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inSingle && !inDouble {
			// Single-line -- comment
			if c == '-' && i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
				out.WriteByte(' ')
				continue
			}
			// Block /* ... */ comment
			if c == '/' && i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++ // skip '/'
				out.WriteByte(' ')
				continue
			}
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		}
		out.WriteByte(c)
	}
	return out.String()
}

// LooksLikeSQL reports whether a string contains a recognizable SQL statement.
func LooksLikeSQL(raw string) bool {
	norm := NormalizeSQL(raw)
	if len(norm) < 10 {
		return false
	}
	// Reject JVM descriptors / internal class names.
	if strings.HasPrefix(norm, "L") && strings.Contains(norm, "/") && strings.HasSuffix(norm, ";") {
		return false
	}
	switch {
	case strings.HasPrefix(norm, "SELECT ") && strings.Contains(norm, " FROM "):
		return true
	case strings.HasPrefix(norm, "INSERT INTO ") || strings.HasPrefix(norm, "INSERT "):
		return strings.Contains(norm, " VALUES") || strings.Contains(norm, " SELECT ")
	case strings.HasPrefix(norm, "UPDATE ") && strings.Contains(norm, " SET "):
		return true
	case strings.HasPrefix(norm, "DELETE FROM ") || (strings.HasPrefix(norm, "DELETE ") && strings.Contains(norm, " FROM ")):
		return true
	case strings.HasPrefix(norm, "ALTER TABLE "):
		return true
	case strings.HasPrefix(norm, "CREATE TABLE ") || strings.HasPrefix(norm, "CREATE INDEX ") || strings.HasPrefix(norm, "CREATE UNIQUE INDEX "):
		return true
	case strings.HasPrefix(norm, "DROP TABLE ") || strings.HasPrefix(norm, "DROP INDEX "):
		return true
	case strings.HasPrefix(norm, "TRUNCATE TABLE "):
		return true
	case strings.HasPrefix(norm, "MERGE INTO "):
		return true
	default:
		return false
	}
}

// ExtractFromSQLFile splits a .sql file into individual SQL statements.
func ExtractFromSQLFile(location string, content []byte) []SQLEntry {
	raw := string(content)
	stmts := splitSQLStatements(raw)
	var out []SQLEntry
	for _, st := range stmts {
		trimmed := strings.TrimSpace(stripLeadingCommentLines(st))
		norm := NormalizeSQL(trimmed)
		if norm == "" || !LooksLikeSQL(trimmed) {
			continue
		}
		out = append(out, SQLEntry{
			SourceKind: SQLSourceFile,
			Location:   location,
			Raw:        trimmed,
			Normalized: norm,
		})
	}
	return out
}

func stripLeadingCommentLines(s string) string {
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "--") {
			i++
			continue
		}
		break
	}
	return strings.Join(lines[i:], "\n")
}

func splitSQLStatements(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inSingle && !inDouble {
			if c == '-' && i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					cur.WriteByte(s[i])
					i++
				}
				if i < len(s) {
					cur.WriteByte('\n')
				}
				continue
			}
			if c == ';' {
				cur.WriteByte(';')
				out = append(out, cur.String())
				cur.Reset()
				continue
			}
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
		} else if c == '"' && !inSingle {
			inDouble = !inDouble
		}
		cur.WriteByte(c)
	}
	if strings.TrimSpace(cur.String()) != "" {
		out = append(out, cur.String())
	}
	return out
}

// ExtractFromMapperXML parses a MyBatis-style mapper XML (safe against XXE:
// Go's encoding/xml never resolves external entities) and extracts <select>,
// <insert>, <update>, and <delete> statements.
func ExtractFromMapperXML(location string, content []byte) []SQLEntry {
	dec := xml.NewDecoder(bytes.NewReader(content))
	dec.Strict = false
	dec.Entity = map[string]string{} // disable custom entity expansion

	var out []SQLEntry
	var stack []string
	inStmt := false
	stmtDepth := 0
	stmtTag := ""
	stmtID := ""
	var buf strings.Builder

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := strings.ToLower(t.Name.Local)
			stack = append(stack, name)
			if !inStmt && (name == "select" || name == "insert" || name == "update" || name == "delete") {
				inStmt = true
				stmtDepth = len(stack)
				stmtTag = name
				stmtID = ""
				for _, a := range t.Attr {
					if strings.EqualFold(a.Name.Local, "id") {
						stmtID = strings.TrimSpace(a.Value)
						break
					}
				}
				buf.Reset()
			}
		case xml.CharData:
			if inStmt {
				buf.Write(t)
				buf.WriteByte(' ')
			}
		case xml.EndElement:
			if inStmt && len(stack) == stmtDepth && strings.EqualFold(t.Name.Local, stmtTag) {
				raw := strings.TrimSpace(buf.String())
				norm := NormalizeSQL(raw)
				if norm != "" {
					loc := location
					if stmtID != "" {
						loc = location + "#" + stmtID
					}
					out = append(out, SQLEntry{
						SourceKind: SQLSourceMapperXML,
						Location:   loc,
						Raw:        raw,
						Normalized: norm,
					})
				}
				inStmt = false
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return out
}

// ExtractFromClass extracts SQL strings from a .class file's constant pool.
func ExtractFromClass(location string, content []byte) []SQLEntry {
	strs, err := ParseClassSQLStrings(content)
	if err != nil {
		return nil
	}
	var out []SQLEntry
	for _, s := range strs {
		norm := NormalizeSQL(s)
		if norm == "" {
			continue
		}
		out = append(out, SQLEntry{
			SourceKind: SQLSourceClass,
			Location:   location,
			Raw:        s,
			Normalized: norm,
		})
	}
	return out
}

// DiffSQL pairs statements by identity (rc5 §4.3(6)): the key and the
// module chain must match; the same change in several modules (one own
// jar shipped in several service packages) is listed once with every
// module. DDL changes come back separately.
func DiffSQL(oldEntries, newEntries []SQLEntry) (changes, ddl []SQLChange) {
	type gk struct{ key, module string }
	group := func(es []SQLEntry) map[gk][]SQLEntry {
		m := map[gk][]SQLEntry{}
		for _, e := range es {
			k := gk{e.Key, e.Module}
			m[k] = append(m[k], e)
		}
		return m
	}
	og, ng := group(oldEntries), group(newEntries)
	keys := map[gk]bool{}
	for k := range og {
		keys[k] = true
	}
	for k := range ng {
		keys[k] = true
	}
	type ckey struct{ typ, key, before, after string }
	merged := map[ckey]*SQLChange{}
	var order []ckey
	add := func(typ string, o, n *SQLEntry, module string) {
		c := SQLChange{ChangeType: typ, SourceKind: SQLSourceMapperXML}
		var ck ckey
		if o != nil {
			c.Key, c.Location, c.StmtType, c.Before, c.DupID = o.Key, o.Location, o.StmtType, o.Raw, o.DupID
			ck.before = o.Normalized
		}
		if n != nil {
			c.Key, c.Location, c.StmtType, c.After = n.Key, n.Location, n.StmtType, n.Raw
			c.DupID = c.DupID || n.DupID
			ck.after = n.Normalized
		}
		ck.typ, ck.key = typ, c.Key
		if m, ok := merged[ck]; ok {
			m.Modules = append(m.Modules, module)
			return
		}
		c.Modules = []string{module}
		merged[ck] = &c
		order = append(order, ck)
	}
	for k := range keys {
		olds, news := og[k], ng[k]
		oldUsed := make([]bool, len(olds))
		newUsed := make([]bool, len(news))
		for oi := range olds {
			for ni := range news {
				if !newUsed[ni] && olds[oi].Normalized == news[ni].Normalized {
					oldUsed[oi], newUsed[ni] = true, true
					break
				}
			}
		}
		var ro, rn []int
		for i := range olds {
			if !oldUsed[i] {
				ro = append(ro, i)
			}
		}
		for i := range news {
			if !newUsed[i] {
				rn = append(rn, i)
			}
		}
		for len(ro) > 0 && len(rn) > 0 {
			add("modified", &olds[ro[0]], &news[rn[0]], k.module)
			ro, rn = ro[1:], rn[1:]
		}
		for _, i := range ro {
			add("deleted", &olds[i], nil, k.module)
		}
		for _, i := range rn {
			add("added", nil, &news[i], k.module)
		}
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i].key != order[j].key {
			return order[i].key < order[j].key
		}
		return order[i].typ < order[j].typ
	})
	for _, ck := range order {
		c := merged[ck]
		sort.Strings(c.Modules)
		if c.StmtType == "ddl" {
			ddl = append(ddl, *c)
		} else {
			changes = append(changes, *c)
		}
	}
	return changes, ddl
}

// sqlModules counts statements per module (last chain element), §4.3(7).
func sqlModules(es []SQLEntry) []SQLModule {
	cnt := map[string]int{}
	for _, e := range es {
		m := e.Module
		if i := strings.LastIndexByte(m, '/'); i >= 0 {
			m = m[i+1:]
		}
		cnt[m]++
	}
	out := make([]SQLModule, 0, len(cnt))
	for n, c := range cnt {
		out = append(out, SQLModule{Name: n, Count: c})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
