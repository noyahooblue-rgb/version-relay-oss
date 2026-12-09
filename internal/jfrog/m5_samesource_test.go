package jfrog

// M5 phase 0 (permPublic condition ③):
// the script-side expansion endpoint and the web Start flow's
// plan must produce identical targets — both go through the same
// EffectiveTemplate + Expand. (Lives in this package because the
// web-layer fixture has no JFrog CLI for the plan's remote
// precheck; the Manager-level comparison is the same code path
// the two HTTP handlers call.)

import "testing"

func TestM5ScriptTargetsSameSourceAsPlan(t *testing.T) {
	fx := newLayerFixtureCustom(t, map[string]string{
		"V1.0.0-demo/app.bin":   "fake-app\n",
		"V2.0.0-demo/数据.dat":    "fake-data\n",
		"V2.0.0-demo/sub/x.txt": "x\n",
	})

	plan, err := fx.mgr.PlanLayer(testLayerRel)
	if err != nil {
		t.Fatalf("PlanLayer: %v", err)
	}
	if len(plan.Folders) != 2 {
		t.Fatalf("plan folders = %d, want 2", len(plan.Folders))
	}

	st, err := fx.mgr.ScriptTargets(testLayerRel)
	if err != nil {
		t.Fatalf("ScriptTargets: %v", err)
	}
	if st.BasePrefix != plan.BasePrefix {
		t.Errorf("base prefix: script %q != plan %q", st.BasePrefix, plan.BasePrefix)
	}
	if st.Batch != "DEMO-BATCH-001" || st.Kind != "正式版本" {
		t.Errorf("batch/kind = %q/%q", st.Batch, st.Kind)
	}
	byName := map[string]string{}
	for _, f := range st.Folders {
		byName[f.Name] = f.TargetPrefix
	}
	for _, pf := range plan.Folders {
		if byName[pf.Name] != pf.TargetPrefix {
			t.Errorf("folder %s: script target %q != plan target %q (not the same Expand source)",
				pf.Name, byName[pf.Name], pf.TargetPrefix)
		}
		delete(byName, pf.Name)
	}
	if len(byName) != 0 {
		t.Errorf("script targets carry folders the plan does not: %v", byName)
	}
}
