package store

import (
	"reflect"
	"testing"
)

func TestSplitRelTrailingSlash(t *testing.T) {
	cases := []struct {
		rel  string
		want []string
	}{
		{"demo/", []string{"demo"}},
		{"demo/sub/", []string{"demo", "sub"}},
		{"DEMO-演示项目/DEMO-BATCH-001/正式版本/V1.0.0-demo/", []string{"DEMO-演示项目", "DEMO-BATCH-001", "正式版本", "V1.0.0-demo"}},
	}
	for _, tc := range cases {
		got, err := SplitRel(tc.rel)
		if err != nil {
			t.Errorf("SplitRel(%q) unexpected err = %v", tc.rel, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("SplitRel(%q) = %v, want %v", tc.rel, got, tc.want)
		}
	}
}

// G-G: path normalization fuzz — trailing slash / empty segment regression (rc2 bookmark bug).
func FuzzSplitRel(f *testing.F) {
	for _, s := range []string{"", "a", "a/b", "a/b/", "a//b", "/a", "../a", "a/./b", "a b/c."} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		segs, err := SplitRel(rel)
		if err != nil {
			return
		}
		for _, s := range segs {
			if s == "" {
				t.Fatalf("SplitRel(%q) yielded empty segment %v", rel, segs)
			}
			if err := ValidateSegment(s); err != nil {
				t.Fatalf("SplitRel(%q) yielded invalid segment %q: %v", rel, s, err)
			}
		}
	})
}
