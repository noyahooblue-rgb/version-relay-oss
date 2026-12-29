package diffstore

import (
	"archive/zip"
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// rc5 batch 4 (design-rc5-field-fixes §4.3/§4.4): the SQL list holds
// only the statements of mapper/sqlMap XML in the own range, paired by
// statement identity. Fixture names are all fictional (DEMO-).

type b4Entry struct {
	name string
	data []byte
}

func b4Zip(t *testing.T, entries ...b4Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(e.data)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func b4E(name, s string) b4Entry { return b4Entry{name, []byte(s)} }

func b4Mapper(ns, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE mapper PUBLIC "-//mybatis.org//DTD Mapper 3.0//EN" "http://mybatis.org/dtd/mybatis-3-mapper.dtd">
<mapper namespace="` + ns + `">` + body + `</mapper>`
}

type b4Ver struct {
	coreVer   string // demo-core jar version
	frag      string // <sql id="cols"> body
	ifTest    string
	stmtProc  string
	literal   string
	indent    string
	gbkText   string
	selectKey string
	hint      string
	comment   string
	sharedSQL string
	other     string // cross-namespace fragment body
	ddl       string // a CREATE TABLE written in a mapper <update>
}

func b4Base() b4Ver {
	return b4Ver{coreVer: "1.0.3", frag: "id, name, status", ifTest: "status != null", stmtProc: "demo_proc_a",
		literal: "a", indent: "SELECT id FROM demo_a WHERE x = 1", gbkText: "张三", selectKey: "SELECT demo_seq.NEXTVAL FROM dual",
		hint: "INDEX(demo_t demo_idx_a)", comment: "plain comment a", sharedSQL: "SELECT id FROM demo_shared", other: "o.id, o.total",
		ddl: "CREATE TABLE demo_tmp (id INT)"}
}

// b4Build writes one version folder: two service zips (each with the
// shared own jar), a fat jar with BOOT-INF/classes mappers, a database
// zip of DDL, a third-party jar with a mapper and a schema script, a
// Spring config XML, and a class with SQL constants.
func b4Build(t *testing.T, v b4Ver) string {
	t.Helper()
	dir := t.TempDir()
	userMapper := b4Mapper("com.demo.user.UserMapper", `<sql id="cols">`+v.frag+`</sql>
  <select id="q1">SELECT <include refid="cols"/> FROM demo_user</select>
  <select id="q2">SELECT <include refid="cols"/> FROM demo_user WHERE id = #{id}</select>
  <select id="q3">SELECT <include refid="com.demo.user.UserMapper.cols"/> FROM demo_user_his</select>
  <select id="byStatus">SELECT id FROM demo_user <where><if test="`+v.ifTest+`">AND status = #{status}</if></where></select>
  <select id="lit">SELECT id FROM demo_user WHERE kind = '`+v.literal+`'</select>
  <select id="ind">`+v.indent+`</select>
  <select id="hinted">SELECT /*+ `+v.hint+` */ id FROM demo_t</select>
  <select id="commented">SELECT /* `+v.comment+` */ id FROM demo_t2</select>
  <select id="withq">WITH x AS (SELECT id FROM demo_a) SELECT * FROM x</select>
  <update id="mergeq">MERGE INTO demo_t USING demo_s ON (demo_t.id = demo_s.id) WHEN MATCHED THEN UPDATE SET demo_t.v = demo_s.v</update>
  <update id="mkTable">`+v.ddl+`</update>
  <select id="crossNs">SELECT <include refid="com.demo.order.OrderMapper.ocols"/> FROM demo_order o</select>
  <select id="dup">SELECT 1 FROM demo_d</select>
  <select id="dup">SELECT 2 FROM demo_d</select>`)
	orderMapper := b4Mapper("com.demo.order.OrderMapper", `<sql id="ocols">`+v.other+`</sql>
  <insert id="add"><selectKey keyProperty="id" resultType="long" order="BEFORE">`+v.selectKey+`</selectKey>INSERT INTO demo_order (id) VALUES (#{id})</insert>`)
	gbkMapper, err := simplifiedchinese.GBK.NewEncoder().String(`<?xml version="1.0" encoding="GBK"?>
<mapper namespace="com.demo.gbk.GbkMapper"><!-- 中文注释 --><select id="byName">SELECT id FROM demo_user WHERE name = '` + v.gbkText + `'</select></mapper>`)
	if err != nil {
		t.Fatal(err)
	}
	sqlMap := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE sqlMap PUBLIC "-//ibatis.apache.org//DTD SQL Map 2.0//EN" "http://ibatis.apache.org/dtd/sql-map-2.dtd">
<sqlMap><statement id="legacyStmt">SELECT id FROM demo_legacy <dynamic prepend="WHERE"><isNotNull property="id">id = #id#</isNotNull></dynamic></statement>
<procedure id="legacyProc">{call ` + v.stmtProc + `(#id#)}</procedure></sqlMap>`
	noNs := func(tbl string) string {
		return `<?xml version="1.0"?><sqlMap><select id="find">SELECT id FROM ` + tbl + `</select></sqlMap>`
	}
	coreJar := b4Zip(t,
		b4E("com/demo/core/mapper/SharedMapper.xml", b4Mapper("com.demo.core.SharedMapper", `<select id="s1">`+v.sharedSQL+`</select>`)),
		b4E("com/demo/a/UserMapper.xml", noNs("demo_a_user")),
		b4E("com/demo/b/UserMapper.xml", noNs("demo_b_user")),
	)
	fat := b4Zip(t,
		b4E("BOOT-INF/classes/mapper/UserMapper.xml", userMapper),
		b4E("BOOT-INF/classes/mapper/OrderMapper.xml", orderMapper),
		b4Entry{"BOOT-INF/classes/mapper/GbkMapper.xml", []byte(gbkMapper)},
		b4E("BOOT-INF/classes/sqlmap/Legacy.xml", sqlMap),
		b4E("BOOT-INF/classes/applicationContext.xml", `<beans><bean id="x"><property name="sql" value="SELECT 1"/></bean></beans>`),
		b4Entry{"BOOT-INF/classes/com/demo/app/Svc.class", []byte("\xca\xfe\xba\xbe SELECT id FROM demo_in_class WHERE v = '" + v.literal + "'")},
		b4Entry{"BOOT-INF/lib/demo-core-" + v.coreVer + ".jar", coreJar},
		b4Entry{"BOOT-INF/lib/thirdparty-sched-2.3.jar", b4Zip(t,
			b4E("org/x/tables.sql", "CREATE TABLE qrtz_"+v.literal+" (id INT);"),
			b4E("org/x/Mapper.xml", b4Mapper("org.x.M", `<select id="tp">SELECT `+v.literal+` FROM t</select>`)))},
	)
	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("demo-svc-a.zip", b4Zip(t, b4Entry{"demo-svc-a/demo-app.jar", fat}))
	write("demo-svc-b.zip", b4Zip(t, b4Entry{"demo-svc-b/lib/demo-core-" + v.coreVer + ".jar", coreJar}))
	write("database-DEMO.zip", b4Zip(t, b4E("ddl/V1__init.sql", "CREATE TABLE demo_x (id INT); ALTER TABLE demo_x ADD c"+v.literal+" INT;"),
		b4E("mapper/DbMapper.xml", b4Mapper("com.demo.db.DbMapper", `<select id="d">SELECT `+v.literal+` FROM demo_db</select>`))))
	return dir
}

func b4Compare(t *testing.T, oldV, newV b4Ver) *Report {
	t.Helper()
	s := b3Store(t)
	o, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4Build(t, oldV), "seal")
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.CaptureFolder("DEMO-PROJ/DEMO-B45/正式版本/DEMO-G-APP_V01.1Y_B45.01", b4Build(t, newV), "seal")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Compare(o.Meta.ID, n.Meta.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func b4Keys(cs []SQLChange) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.ChangeType+" "+c.Key)
	}
	sort.Strings(out)
	return out
}

func b4Want(t *testing.T, rep *Report, want ...string) {
	t.Helper()
	got := b4Keys(rep.SQLChanges)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("SQL changes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// §4.4-1/4/7/11: unchanged statements, a new own-jar version, DDL
// packages, third-party jars and SQL inside classes give no SQL change.
func TestRC5B4NoChangeAcrossNoise(t *testing.T) {
	newV := b4Base()
	newV.coreVer = "1.0.4"
	rep := b4Compare(t, b4Base(), newV)
	b4Want(t, rep)
	if len(rep.SQLDDLChanges) != 0 {
		t.Fatalf("DDL changes %+v", rep.SQLDDLChanges)
	}
	// Literal changes that only touch the DDL zip, the third-party jar
	// and the class constant: still nothing in the SQL list.
	s := b3Store(t)
	o, _ := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4Build(t, b4Base()), "seal")
	for _, e := range o.SQLEntries {
		for _, bad := range []string{"qrtz_", "demo_in_class", "demo_db", "demo_x", "org.x.M"} {
			if strings.Contains(e.Raw+e.Key, bad) {
				t.Errorf("out-of-scope statement extracted: %+v", e)
			}
		}
		if e.SourceKind != SQLSourceMapperXML {
			t.Errorf("non-mapper source %q", e.SourceKind)
		}
	}
}

// §4.4-2/3/8/12/13/15: what counts as a change.
func TestRC5B4WhatChanges(t *testing.T) {
	newV := b4Base()
	newV.frag = "id, name, status, email"                  // fragment: q1, q2, q3 modified
	newV.ifTest = "status != null and status != ''"        // byStatus
	newV.literal = "A"                                     // lit (literal case matters)
	newV.indent = "select   id\n  from DEMO_A where X = 1" // ind: whitespace/keyword case only
	newV.gbkText = "李四"                                    // GbkMapper.byName
	newV.selectKey = "SELECT demo_seq2.NEXTVAL FROM dual"
	newV.hint = "INDEX(demo_t demo_idx_b)"   // hinted
	newV.comment = "plain comment b"         // commented: no change
	newV.other = "o.id, o.total, o.currency" // crossNs via OrderMapper.ocols
	rep := b4Compare(t, b4Base(), newV)
	b4Want(t, rep,
		"modified com.demo.user.UserMapper.q1",
		"modified com.demo.user.UserMapper.q2",
		"modified com.demo.user.UserMapper.q3",
		"modified com.demo.user.UserMapper.byStatus",
		"modified com.demo.user.UserMapper.lit",
		"modified com.demo.gbk.GbkMapper.byName",
		"modified com.demo.order.OrderMapper.add#selectKey",
		"modified com.demo.user.UserMapper.hinted",
		"modified com.demo.user.UserMapper.crossNs",
	)
	for _, c := range rep.SQLChanges {
		if c.Key == "com.demo.gbk.GbkMapper.byName" && (!strings.Contains(c.Before, "张三") || !strings.Contains(c.After, "李四")) {
			t.Errorf("GBK text not decoded: %+v", c)
		}
		if c.Key == "com.demo.user.UserMapper.byStatus" && !strings.Contains(c.After, "[IF") {
			t.Errorf("dynamic structure lost: %q", c.After)
		}
	}
}

// §4.4-5/6/14 and statement types (§4.3(5)): one change per statement
// even when the own jar sits in two service packages; iBatis statement
// and procedure; same-name XML without a namespace stays apart.
func TestRC5B4IdentityAndTypes(t *testing.T) {
	newV := b4Base()
	newV.sharedSQL = "SELECT id, v FROM demo_shared"
	newV.stmtProc = "demo_proc_b"
	rep := b4Compare(t, b4Base(), newV)
	// rc6 B4: SQLChanges holds DML only; non-DML (<procedure>) is folded into SQLDDLChanges.
	b4Want(t, rep,
		"modified com.demo.core.SharedMapper.s1",
	)
	for _, c := range rep.SQLChanges {
		// The own jar sits in demo-svc-a (inside demo-app) and in
		// demo-svc-b: one change, two modules.
		if c.Key == "com.demo.core.SharedMapper.s1" && len(c.Modules) != 2 {
			t.Errorf("shared statement modules = %v, want 2", c.Modules)
		}
	}
	foundProc := false
	for _, c := range rep.SQLDDLChanges {
		if c.Key == "demo-app!/BOOT-INF/classes/sqlmap/Legacy.xml#legacyProc" && c.StmtType == "procedure" {
			foundProc = true
		}
	}
	if !foundProc {
		t.Errorf("expected procedure change in SQLDDLChanges, got %+v", rep.SQLDDLChanges)
	}

	s := b3Store(t)
	snap, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", b4Build(t, b4Base()), "seal")
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]string{}
	keys := map[string]int{}
	dups := 0
	for _, e := range snap.SQLEntries {
		types[e.Key] = e.StmtType
		keys[e.Key]++
		if e.DupID {
			dups++
		}
	}
	for k, want := range map[string]string{
		"com.demo.user.UserMapper.withq":                          "query",
		"com.demo.user.UserMapper.mergeq":                         "merge",
		"com.demo.user.UserMapper.mkTable":                        "ddl",
		"demo-app!/BOOT-INF/classes/sqlmap/Legacy.xml#legacyStmt": "query",
		"com.demo.order.OrderMapper.add":                          "insert",
	} {
		if types[k] != want {
			t.Errorf("%s type %q, want %q", k, types[k], want)
		}
	}
	if keys["demo-core!/com/demo/a/UserMapper.xml#find"] == 0 || keys["demo-core!/com/demo/b/UserMapper.xml#find"] == 0 {
		t.Errorf("same-name XML without namespace collided: %v", keys)
	}
	if dups != 2 {
		t.Errorf("duplicate id entries flagged = %d, want 2", dups)
	}
	if strings.Contains(snap.SQLEntries[0].Raw, "<include") {
		t.Error("include not expanded")
	}
}

// §4.3(5): DDL written in a mapper is kept apart from the SQL list;
// §4.3(7): the report lists the modules that hold SQL.
func TestRC5B4DDLAndModules(t *testing.T) {
	newV := b4Base()
	newV.ddl = "CREATE TABLE demo_tmp (id INT, v INT)"
	rep := b4Compare(t, b4Base(), newV)
	b4Want(t, rep)
	if len(rep.SQLDDLChanges) != 1 || rep.SQLDDLChanges[0].Key != "com.demo.user.UserMapper.mkTable" {
		t.Fatalf("DDL changes = %+v, want mkTable", rep.SQLDDLChanges)
	}
	mods := map[string]int{}
	for _, m := range rep.SQLModules {
		mods[m.Name] = m.Count
	}
	if mods["demo-app"] == 0 || mods["demo-core"] == 0 || mods["thirdparty-sched"] != 0 || mods["database-DEMO"] != 0 {
		t.Fatalf("SQL modules = %+v", rep.SQLModules)
	}
}

// §4.4-16: a mapper bigger than the 2 MB blob cap is still read; a
// nested package over the in-memory limit is listed as not scanned.
func TestRC5B4SizeLimitsNotSilent(t *testing.T) {
	old := maxSnapInMemZipBytes
	maxSnapInMemZipBytes = 1 << 20
	t.Cleanup(func() { maxSnapInMemZipBytes = old })
	var big strings.Builder
	big.WriteString(`<?xml version="1.0"?><mapper namespace="com.demo.big.BigMapper"><select id="big">SELECT id FROM demo_big</select><!--`)
	for big.Len() < 3<<20 {
		big.WriteString("padding padding padding padding ")
	}
	big.WriteString(`--></mapper>`)
	pad := make([]byte, 2<<20) // incompressible, so the nested jar itself is > 1 MB
	_, _ = rand.New(rand.NewSource(1)).Read(pad)
	dir := t.TempDir()
	// demo-app.jar sits on disk (read from the file); its nested own
	// jar is over the (lowered) in-memory limit.
	app := b4Zip(t, b4E("BOOT-INF/classes/mapper/BigMapper.xml", big.String()),
		b4Entry{"BOOT-INF/lib/demo-huge-1.0.jar", b4Zip(t, b4Entry{"pad.bin", pad},
			b4E("m/HugeMapper.xml", b4Mapper("com.demo.huge.H", `<select id="h">SELECT 1</select>`)))})
	_ = os.WriteFile(filepath.Join(dir, "demo-app.jar"), app, 0o644)
	s := b3Store(t)
	s.SetMaxNested(64 << 10) // nor may it be opened from a file
	snap, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range snap.SQLEntries {
		if e.Key == "com.demo.big.BigMapper.big" {
			found = true
		}
	}
	if !found {
		t.Error("3 MB mapper not scanned")
	}
	if len(snap.SQLUnscanned) != 1 || !strings.Contains(snap.SQLUnscanned[0].Location, "demo-huge") {
		t.Errorf("unscanned = %+v, want the oversized demo-huge jar", snap.SQLUnscanned)
	}
	for _, u := range snap.SQLUnscanned {
		if strings.Contains(u.Location, dir) {
			t.Error("server path leaked into the unscanned list")
		}
	}
}

// A mapper with an unknown charset or broken XML is listed, not
// silently dropped.
func TestRC5B4UnparsableListed(t *testing.T) {
	dir := t.TempDir()
	app := b4Zip(t,
		b4E("BOOT-INF/classes/mapper/Bad.xml", `<?xml version="1.0" encoding="DEMO-NO-SUCH"?><mapper namespace="x"><select id="a">SELECT 1</select></mapper>`),
		b4E("BOOT-INF/classes/mapper/Broken.xml", `<mapper namespace="y"><select id="a">SELECT 1</sel`),
	)
	_ = os.WriteFile(filepath.Join(dir, "demo-app.jar"), app, 0o644)
	s := b3Store(t)
	snap, err := s.CaptureFolder("DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44.01", dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.SQLUnparsable) != 2 {
		t.Fatalf("unparsable = %v, want Bad.xml and Broken.xml", snap.SQLUnparsable)
	}
}
