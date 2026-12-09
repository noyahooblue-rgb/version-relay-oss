package jfrog

// 0.8.3 batch 3, follow-up B of the batch-1 walkthrough:
// the zero-value classification state "" (classifyRemote returns
// it together with an error) must not render as 「未知状态 ""」
// in the folder's undetermined reason — it gets its own human
// wording. A genuinely unknown non-empty state keeps the quoted
// form so the offending value stays visible.

import (
	"strings"
	"testing"
)

func TestV083UnknownClassReasonWording(t *testing.T) {
	// Empty state, both call sites （执行预检 / 传前复核）: the
	// dedicated human wording, non-empty, and no quoted empty
	// string anywhere.
	for _, stage := range []string{"执行预检", "传前复核"} {
		got := unknownClassReason(stage, "")
		want := stage + "：远端状态未判定（预检未完成或出错），无法判定（不按可上传处理）"
		if got != want {
			t.Fatalf("unknownClassReason(%q, \"\") = %q, want %q", stage, got, want)
		}
		if strings.Contains(got, `""`) || strings.Contains(got, "未知状态") {
			t.Fatalf("empty-state reason still exposes the raw state: %q", got)
		}
	}
	// Unknown non-empty state: quoted form preserved for diagnosis.
	got := unknownClassReason("执行预检", "weird")
	want := `执行预检分类出现未知状态 "weird"，无法判定（不按可上传处理）`
	if got != want {
		t.Fatalf("unknownClassReason(执行预检, weird) = %q, want %q", got, want)
	}
	// The four known states never reach this helper's contract —
	// pin that the helper is only about the off-table values by
	// checking it does not accidentally swallow a known one into
	// the empty-state wording.
	if got := unknownClassReason("执行预检", ClassBlocked); !strings.Contains(got, `"blocked"`) {
		t.Fatalf("known state passed through helper = %q, want quoted form", got)
	}
}
