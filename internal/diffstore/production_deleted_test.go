package diffstore

import "testing"

// 12-20 (审查 d4m8txm4 P2-1): a deleted version's old snapshots must not
// lend their 已上生产 mark to a same-name version uploaded again.
func TestProductionForIgnoresDeletedSnapshots(t *testing.T) {
	s := b3Store(t)
	g := rc6Cap(t, s, "DEMO-PROJ/DEMO-B44/正式版本/DEMO-G-APP_V01.1Y_B44", "g")
	if _, err := s.SetProduction(g.ID, true, "demo-admin"); err != nil {
		t.Fatal(err)
	}
	if !s.ProductionFor(g.VersionRel) {
		t.Fatal("setup: ProductionFor = false")
	}
	s.MarkSourceDeleted(g.VersionRel, true)
	if s.ProductionFor(g.VersionRel) {
		t.Fatal("ProductionFor still true after the version was deleted")
	}
	rc6Cap(t, s, g.VersionRel, "g2")
	if s.ProductionFor(g.VersionRel) {
		t.Fatal("a re-uploaded same-name version inherited the deleted version's 已上生产 mark")
	}
	s.MarkSourceDeleted(g.VersionRel, false)
	if !s.ProductionFor(g.VersionRel) {
		t.Fatal("restoring the deleted version must bring its mark back")
	}
}
