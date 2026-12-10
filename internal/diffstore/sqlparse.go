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

// NormalizeSQL canonicalizes a SQL string for comparison per N9-06:
// strips SQL comments, collapses whitespace/newlines, trims trailing semicolons,
// and uppercases keywords/identifiers so indentation/case-only edits are ignored.
func NormalizeSQL(raw string) string {
	cleaned := stripSQLComments(raw)
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	joined = strings.TrimSpace(strings.TrimRight(joined, ";"))
	return strings.ToUpper(joined)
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

// sqlAnchor extracts a rough statement anchor (verb + target table) to pair
// modified statements at the same location cleanly.
func sqlAnchor(norm string) string {
	fields := strings.Fields(norm)
	if len(fields) == 0 {
		return ""
	}
	verb := fields[0]
	for i := 0; i < len(fields)-1; i++ {
		switch fields[i] {
		case "FROM", "INTO", "TABLE":
			return verb + ":" + strings.Trim(fields[i+1], "`\"()[]")
		case "UPDATE":
			return verb + ":" + strings.Trim(fields[i+1], "`\"()[]")
		}
	}
	return verb
}

// DiffSQL compares old and new SQL entries, ignoring whitespace/case-only edits.
func DiffSQL(oldEntries, newEntries []SQLEntry) []SQLChange {
	type locKey struct {
		kind string
		loc  string
	}
	oldByLoc := make(map[locKey][]SQLEntry)
	newByLoc := make(map[locKey][]SQLEntry)
	locSet := make(map[locKey]bool)

	for _, e := range oldEntries {
		k := locKey{e.SourceKind, e.Location}
		oldByLoc[k] = append(oldByLoc[k], e)
		locSet[k] = true
	}
	for _, e := range newEntries {
		k := locKey{e.SourceKind, e.Location}
		newByLoc[k] = append(newByLoc[k], e)
		locSet[k] = true
	}

	keys := make([]locKey, 0, len(locSet))
	for k := range locSet {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].loc < keys[j].loc
	})

	var changes []SQLChange
	for _, k := range keys {
		olds := oldByLoc[k]
		news := newByLoc[k]

		// Cancel exact normalized matches first (ignores indentation/casing).
		oldUsed := make([]bool, len(olds))
		newUsed := make([]bool, len(news))
		for oi, o := range olds {
			for ni, n := range news {
				if !newUsed[ni] && o.Normalized == n.Normalized {
					oldUsed[oi] = true
					newUsed[ni] = true
					break
				}
			}
		}

		// Pair remaining unmatched statements at the same location with matching anchor as "modified".
		for oi, o := range olds {
			if oldUsed[oi] {
				continue
			}
			oa := sqlAnchor(o.Normalized)
			for ni, n := range news {
				if newUsed[ni] {
					continue
				}
				if oa != "" && oa == sqlAnchor(n.Normalized) {
					oldUsed[oi] = true
					newUsed[ni] = true
					changes = append(changes, SQLChange{
						ChangeType: "modified",
						SourceKind: k.kind,
						Location:   k.loc,
						Before:     o.Raw,
						After:      n.Raw,
					})
					break
				}
			}
		}

		// If a single unmatched old and single unmatched new remain at the same location, pair as modified.
		remOld := make([]int, 0)
		remNew := make([]int, 0)
		for oi := range olds {
			if !oldUsed[oi] {
				remOld = append(remOld, oi)
			}
		}
		for ni := range news {
			if !newUsed[ni] {
				remNew = append(remNew, ni)
			}
		}
		if len(remOld) == 1 && len(remNew) == 1 {
			changes = append(changes, SQLChange{
				ChangeType: "modified",
				SourceKind: k.kind,
				Location:   k.loc,
				Before:     olds[remOld[0]].Raw,
				After:      news[remNew[0]].Raw,
			})
			continue
		}

		for _, oi := range remOld {
			changes = append(changes, SQLChange{
				ChangeType: "deleted",
				SourceKind: k.kind,
				Location:   k.loc,
				Before:     olds[oi].Raw,
			})
		}
		for _, ni := range remNew {
			changes = append(changes, SQLChange{
				ChangeType: "added",
				SourceKind: k.kind,
				Location:   k.loc,
				After:      news[ni].Raw,
			})
		}
	}
	return changes
}
