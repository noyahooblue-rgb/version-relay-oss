package diffstore

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func makeNestedZip(t *testing.T, dst string, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeZipBytes(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "inner.jar")
	makeNestedZip(t, tmp, files)
	b, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRC6B4_ParseJarNameVersion(t *testing.T) {
	cases := []struct {
		file    string
		wantArt string
		wantVer string
	}{
		{"guava-32.1.3-jre.jar", "guava", "32.1.3-jre"},
		{"spring-core-5.3.30.jar", "spring-core", "5.3.30"},
		{"jackson-databind-2.15.2-RELEASE.jar", "jackson-databind", "2.15.2-RELEASE"},
		{"demo-lib-1.0.0-SNAPSHOT.jar", "demo-lib", "1.0.0-SNAPSHOT"},
		{"commons-lang3-3.14.0.jar", "commons-lang3", "3.14.0"},
		{"plain-tool.jar", "plain-tool", ""},
	}
	for _, tc := range cases {
		art, ver := ParseJarNameVersion(tc.file)
		if art != tc.wantArt || ver != tc.wantVer {
			t.Errorf("ParseJarNameVersion(%q) = (%q, %q), want (%q, %q)", tc.file, art, ver, tc.wantArt, tc.wantVer)
		}
	}
}

func TestRC6B4_JarDiff_NameAndVersionAndSQLGroupedByProject(t *testing.T) {
	st := b3Store(t)
	cfg := st.Config()
	cfg.OwnJarPrefixes = []string{"demo-"}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	v1Dir := filepath.Join(root, "DEMO-P", "DEMO-B1", "正式版本", "DEMO-G-APP_V01.1Y_B01.01")
	v2Dir := filepath.Join(root, "DEMO-P", "DEMO-B1", "正式版本", "DEMO-G-APP_V01.1Y_B02.01")

	mapperOrderV1 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.order.OrderMapper">
  <select id="findById">select id, amt from t_order where id = #{id}</select>
  <insert id="createOrder">insert into t_order(id, amt) values(#{id}, #{amt})</insert>
  <statement id="callProc">call sp_rebuild_order()</statement>
  <statement id="ddlTmp">create table t_tmp(id int)</statement>
</mapper>`
	mapperOrderV2 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.order.OrderMapper">
  <select id="findById">select id, amt, status from t_order where id = #{id}</select>
  <insert id="createOrder">insert into t_order(id, amt) values(#{id}, #{amt})</insert>
  <update id="markPaid">update t_order set status = 'PAID' where id = #{id}</update>
  <statement id="callProc">call sp_rebuild_order_v2()</statement>
  <statement id="ddlTmp">create table t_tmp(id int, x int)</statement>
</mapper>`
	mapperPayV1 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.pay.PayMapper">
  <delete id="removeOld">delete from t_pay where id = #{id}</delete>
</mapper>`
	mapperPayV2 := `<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.pay.PayMapper">
</mapper>`

	// Project 1: demo-order (version changes 1.0.0 -> 1.1.0), third-party jars upgraded/downgraded/added/deleted/modified
	makeNestedZip(t, filepath.Join(v1Dir, "demo-order-1.0.0.jar"), map[string][]byte{
		"BOOT-INF/classes/mapper/OrderMapper.xml":  []byte(mapperOrderV1),
		"BOOT-INF/lib/guava-31.1-jre.jar":          makeZipBytes(t, map[string][]byte{"a.txt": []byte("g1")}),
		"BOOT-INF/lib/jackson-databind-2.15.2.jar": makeZipBytes(t, map[string][]byte{"a.txt": []byte("j2")}),
		"BOOT-INF/lib/log4j-api-2.17.1.jar":        makeZipBytes(t, map[string][]byte{"a.txt": []byte("l1")}),
		"BOOT-INF/lib/custom-ext-1.0.0.jar":        makeZipBytes(t, map[string][]byte{"a.txt": []byte("c1")}),
	})
	makeNestedZip(t, filepath.Join(v2Dir, "demo-order-1.1.0.jar"), map[string][]byte{
		"BOOT-INF/classes/mapper/OrderMapper.xml":  []byte(mapperOrderV2),
		"BOOT-INF/lib/guava-32.1.3-jre.jar":        makeZipBytes(t, map[string][]byte{"a.txt": []byte("g2")}),
		"BOOT-INF/lib/jackson-databind-2.14.0.jar": makeZipBytes(t, map[string][]byte{"a.txt": []byte("j1")}),
		"BOOT-INF/lib/commons-lang3-3.14.0.jar":    makeZipBytes(t, map[string][]byte{"a.txt": []byte("cl")}),
		"BOOT-INF/lib/custom-ext-1.0.0.jar":        makeZipBytes(t, map[string][]byte{"a.txt": []byte("c2")}),
	})

	// Project 2: demo-pay (SQL deleted)
	makeNestedZip(t, filepath.Join(v1Dir, "demo-pay-1.0.0.jar"), map[string][]byte{
		"BOOT-INF/classes/mapper/PayMapper.xml": []byte(mapperPayV1),
	})
	makeNestedZip(t, filepath.Join(v2Dir, "demo-pay-1.0.0.jar"), map[string][]byte{
		"BOOT-INF/classes/mapper/PayMapper.xml": []byte(mapperPayV2),
	})

	s1, err := st.CaptureFolder("DEMO-P/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B01.01", v1Dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := st.CaptureFolder("DEMO-P/DEMO-B1/正式版本/DEMO-G-APP_V01.1Y_B02.01", v2Dir, "seal")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := st.Compare(s1.Meta.ID, s2.Meta.ID, "same_batch")
	if err != nil {
		t.Fatal(err)
	}

	// Verify third-party jars matched by artifact + version (5 entries, not deleted+added pairs)
	byArt := map[string]JarDiff{}
	for _, j := range rep.ThirdPartyJars {
		byArt[j.Artifact] = j
	}
	if len(rep.ThirdPartyJars) != 5 {
		t.Fatalf("ThirdPartyJars len = %d, want 5; got %+v", len(rep.ThirdPartyJars), rep.ThirdPartyJars)
	}
	if g := byArt["guava"]; g.ChangeType != "upgraded" || g.OldVersion != "31.1-jre" || g.NewVersion != "32.1.3-jre" || g.Project != "demo-order" {
		t.Errorf("guava diff = %+v, want upgraded 31.1-jre->32.1.3-jre in demo-order", g)
	}
	if jk := byArt["jackson-databind"]; jk.ChangeType != "downgraded" || jk.OldVersion != "2.15.2" || jk.NewVersion != "2.14.0" {
		t.Errorf("jackson-databind diff = %+v, want downgraded 2.15.2->2.14.0", jk)
	}
	if cl := byArt["commons-lang3"]; cl.ChangeType != "added" || cl.NewVersion != "3.14.0" {
		t.Errorf("commons-lang3 diff = %+v, want added 3.14.0", cl)
	}
	if l4 := byArt["log4j-api"]; l4.ChangeType != "deleted" || l4.OldVersion != "2.17.1" {
		t.Errorf("log4j-api diff = %+v, want deleted 2.17.1", l4)
	}
	if cx := byArt["custom-ext"]; cx.ChangeType != "modified" || cx.OldVersion != "1.0.0" || cx.NewVersion != "1.0.0" {
		t.Errorf("custom-ext diff = %+v, want modified 1.0.0", cx)
	}

	// Verify SQLChanges contains DML only (no DDL, no procedure) and SQLGroups groups by project
	for _, sc := range rep.SQLChanges {
		if sc.StmtType != "query" && sc.StmtType != "insert" && sc.StmtType != "update" && sc.StmtType != "delete" && sc.StmtType != "merge" {
			t.Errorf("non-DML statement leaked into SQLChanges: %+v", sc)
		}
	}
	if len(rep.SQLChanges) != 3 {
		t.Fatalf("SQLChanges len = %d, want 3 (order findById mod + markPaid add + pay removeOld del); got %+v", len(rep.SQLChanges), rep.SQLChanges)
	}
	if len(rep.SQLGroups) != 2 {
		t.Fatalf("SQLGroups len = %d, want 2 (demo-order, demo-pay); got %+v", len(rep.SQLGroups), rep.SQLGroups)
	}
	if rep.SQLGroups[0].Project != "demo-order" || rep.SQLGroups[0].Added != 1 || rep.SQLGroups[0].Modified != 1 || rep.SQLGroups[0].Deleted != 0 {
		t.Errorf("SQLGroups[0] = %+v, want demo-order (+1 ~1 -0)", rep.SQLGroups[0])
	}
	if rep.SQLGroups[1].Project != "demo-pay" || rep.SQLGroups[1].Deleted != 1 {
		t.Errorf("SQLGroups[1] = %+v, want demo-pay (-1)", rep.SQLGroups[1])
	}
}

func TestRC6B4_ParseJarNameVersion_Log4j12API(t *testing.T) {
	cases := []struct {
		in      string
		wantArt string
		wantVer string
	}{
		{"log4j-1.2-api-2.17.1.jar", "log4j-1.2-api", "2.17.1"},
		{"guava-31.1-jre.jar", "guava", "31.1-jre"},
		{"commons-lang3-3.12.0.jar", "commons-lang3", "3.12.0"},
		{"netty-transport-native-epoll-4.1.100.Final-linux-x86_64.jar", "netty-transport-native-epoll", "4.1.100.Final-linux-x86_64"},
		{"spring-boot-starter-web-2.7.14.jar", "spring-boot-starter-web", "2.7.14"},
		{"plain-unversioned.jar", "plain-unversioned", ""},
	}
	for _, tc := range cases {
		art, ver := ParseJarNameVersion(tc.in)
		if art != tc.wantArt || ver != tc.wantVer {
			t.Errorf("ParseJarNameVersion(%q) = (%q, %q), want (%q, %q)", tc.in, art, ver, tc.wantArt, tc.wantVer)
		}
	}
}

func TestRC6B4_DiffThirdPartyJars_MultiJarSameKey(t *testing.T) {
	// Same artifact ("netty-tcnative") appears twice in the same lib dir
	// (e.g. two classifiers or duplicate versions); neither should be silently dropped.
	oldFiles := []FileRecord{
		{Path: "demo-svc-1.0.jar!/BOOT-INF/lib/netty-tcnative-2.0.60-linux.jar", IsThirdPartyJar: true, Size: 100, SHA256: "a1"},
		{Path: "demo-svc-1.0.jar!/BOOT-INF/lib/netty-tcnative-2.0.60-osx.jar", IsThirdPartyJar: true, Size: 100, SHA256: "a2"},
	}
	newFiles := []FileRecord{
		{Path: "demo-svc-1.1.jar!/BOOT-INF/lib/netty-tcnative-2.0.61-linux.jar", IsThirdPartyJar: true, Size: 110, SHA256: "b1"},
		{Path: "demo-svc-1.1.jar!/BOOT-INF/lib/netty-tcnative-2.0.61-osx.jar", IsThirdPartyJar: true, Size: 110, SHA256: "b2"},
		{Path: "demo-svc-1.1.jar!/BOOT-INF/lib/netty-tcnative-2.0.61-windows.jar", IsThirdPartyJar: true, Size: 120, SHA256: "b3"},
	}
	diffs := DiffThirdPartyJars(oldFiles, newFiles)
	if len(diffs) != 3 {
		t.Fatalf("expected 3 jar diffs (2 upgraded + 1 added), got %d: %+v", len(diffs), diffs)
	}
	counts := map[string]int{}
	for _, d := range diffs {
		counts[d.ChangeType]++
	}
	if counts["upgraded"] != 2 || counts["added"] != 1 {
		t.Fatalf("unexpected change counts %+v from %+v", counts, diffs)
	}
}
