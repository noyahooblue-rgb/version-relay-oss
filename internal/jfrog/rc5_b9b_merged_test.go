package jfrog

import (
	"context"
	"strings"
	"testing"
)

// rc5 §16.1: the precheck queries all selected folders at once.

func TestRC5B9bCommonSearchPrefix(t *testing.T) {
	cases := []struct {
		in   []string
		want string
		ok   bool
	}{
		{[]string{"r/DEMO-B/正式版本/V1/", "r/DEMO-B/正式版本/V2/"}, "r/DEMO-B/正式版本/", true},
		{[]string{"r/V1/", "r/V2/"}, "r/", false}, // never the repository root
		{[]string{"r/DEMO-a/V1/", "r/DEMO-ab/V2/"}, "r/", false},
		{[]string{"r/DEMO-B/V1/", "r/DEMO-B/V1/"}, "r/DEMO-B/V1/", true},
		{[]string{"r1/DEMO-B/V1/", "r2/DEMO-B/V1/"}, "", false},
	}
	for _, c := range cases {
		got, ok := commonSearchPrefix(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("commonSearchPrefix(%v) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestRC5B9bMergedQueryOneSearchSplitPerFolder(t *testing.T) {
	fx := newFixture(t)
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/DEMO-B/T/V1/a.bin":  strings.Repeat("a", 64),
		"vr-test-repo/DEMO-B/T/V2/b.bin":  strings.Repeat("b", 64),
		"vr-test-repo/DEMO-B/T/V3/c.bin":  strings.Repeat("c", 64), // not selected
		"vr-test-repo/DEMO-B/T/V10/d.bin": strings.Repeat("d", 64), // V1 must not swallow V10
	})
	before := stubSearches(t, fx.stateEnv)
	got := fx.mgr.snapshotPrefixes(context.Background(), []string{
		"vr-test-repo/DEMO-B/T/V1/", "vr-test-repo/DEMO-B/T/V2/", "vr-test-repo/DEMO-B/T/V1/",
	})
	if n := stubSearches(t, fx.stateEnv) - before; n != 2 {
		t.Fatalf("merged query must be ONE paged search (1 page + the empty end page = 2 calls), got %d", n)
	}
	v1 := got["vr-test-repo/DEMO-B/T/V1/"]
	v2 := got["vr-test-repo/DEMO-B/T/V2/"]
	if v1.err != nil || v2.err != nil {
		t.Fatalf("errors: %v %v", v1.err, v2.err)
	}
	if len(v1.remote) != 1 || len(v2.remote) != 1 {
		t.Fatalf("split wrong: V1=%v V2=%v", v1.remote, v2.remote)
	}
	if _, ok := v1.remote["a.bin"]; !ok {
		t.Fatalf("V1 slice must be folder-relative: %v", v1.remote)
	}
	if _, ok := v2.remote["b.bin"]; !ok {
		t.Fatalf("V2 slice must be folder-relative: %v", v2.remote)
	}
}

func TestRC5B9bShallowPrefixesSearchedSeparately(t *testing.T) {
	fx := newFixture(t)
	stubSeed(t, fx.stateEnv, map[string]string{
		"vr-test-repo/V1/a.bin": strings.Repeat("a", 64),
		"vr-test-repo/V2/b.bin": strings.Repeat("b", 64),
	})
	before := stubSearches(t, fx.stateEnv)
	got := fx.mgr.snapshotPrefixes(context.Background(), []string{"vr-test-repo/V1/", "vr-test-repo/V2/"})
	if n := stubSearches(t, fx.stateEnv) - before; n != 4 {
		t.Fatalf("prefixes sharing only the repository root are searched one by one (2 x 2 calls), got %d", n)
	}
	if len(got["vr-test-repo/V1/"].remote) != 1 || len(got["vr-test-repo/V2/"].remote) != 1 {
		t.Fatalf("got %+v", got)
	}
}
