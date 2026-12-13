package diffstore

import "testing"

func TestRC6B2CleanableFeatures(t *testing.T) {
	names := []string{
		"DEMO-G-APP_V01.1Y_B61.03",
		"DEMO-G-APP_V01.1Y_B61.04",
		"DEMO-G-APP_V01.1Y_B61.10", // numeric, not lexical: 10 > 04
		"DEMO-G-APP_V01.1O_B61.01", // other sub-version: alone, kept
		"DEMO-H-APP_V01.1Y_B61.01", // other app: alone, kept
		"not-a-version",
	}
	got := CleanableFeatures(DefaultVersionPattern, names)
	want := map[string]string{
		"DEMO-G-APP_V01.1Y_B61.03": "DEMO-G-APP_V01.1Y_B61.10",
		"DEMO-G-APP_V01.1Y_B61.04": "DEMO-G-APP_V01.1Y_B61.10",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s -> %q, want %q (all %v)", k, got[k], v, got)
		}
	}
	if len(CleanableFeatures(DefaultVersionPattern, []string{"DEMO-G-APP_V01.1Y_B61.03"})) != 0 {
		t.Fatal("a lone 功能版本 must never be cleanable")
	}
}
