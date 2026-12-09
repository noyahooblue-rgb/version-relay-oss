package jfrog

// 0.8.3 status-key separation tests (third
// item #2): every derived folder status ships a stable English
// key (status_key) plus copy-table display text (status_text).
// Through 0.8.3 the legacy Chinese status string shipped in
// parallel; 0.8.4 drops it from the wire,
// so the wire assertions below pin key + text present and the
// legacy field absent. The one wording change: has-extras
// displays 「有清单外文件」 while its internal string remains
// 「有多余文件」.

import (
	"encoding/json"
	"strings"
	"testing"
)

// The key table must cover the whole §4 status set plus the
// history status, keys must be unique, and display text must
// come from the copy table (only has-extras differs from the
// legacy string).
func TestV083StatusKeyTableCoverage(t *testing.T) {
	all := []string{
		StatusInProgress, StatusNotUploadable, StatusUploaded,
		StatusUploadedOld, StatusStale, StatusBlocked,
		StatusFailedRetry, StatusHasExtras, StatusNotUploaded,
		StatusRecheckOK, StatusStoppedResumable, StatusHistory,
	}
	seen := map[string]string{}
	for _, st := range all {
		key := StatusKeyFor(st)
		if key == "" {
			t.Errorf("status %q has no key", st)
			continue
		}
		if prev, dup := seen[key]; dup {
			t.Errorf("key %q shared by %q and %q", key, prev, st)
		}
		seen[key] = st
		text := StatusTextFor(st)
		if text == "" {
			t.Errorf("status %q (key %q) has no display text", st, key)
		}
		if st != StatusHasExtras && text != st {
			t.Errorf("display text for %q = %q, want the legacy wording unchanged", st, text)
		}
	}
	if got := StatusKeyFor(StatusHasExtras); got != "extra" {
		t.Errorf("has-extras key = %q, want %q", got, "extra")
	}
	if got := StatusTextFor(StatusHasExtras); got != "有清单外文件" {
		t.Errorf("has-extras display text = %q, want 有清单外文件", got)
	}
	if got := StatusKeyFor(StatusHistory); got != "j-history" {
		t.Errorf("history key = %q, want the pre-existing j-history (StatusKeyHistory)", got)
	}
	if got := StatusKeyFor("不存在的状态"); got != "" {
		t.Errorf("unknown status key = %q, want empty", got)
	}
}

// End to end through FolderStatuses: a has-extras folder's
// internal status string stays the legacy one, with key
// "extra" and the new display text; uploaded / not-uploaded
// folders carry their keys with display text identical to the
// internal string. The JSON wire carries key + text only —
// the legacy status field was dropped in 0.8.4.
func TestV083FolderStatusCarriesKeyAndText(t *testing.T) {
	// Not uploaded yet: fresh sealed fixture, no task.
	fx := newFixture(t)
	fs := statusOf(t, fx.mgr, testLayerRel, "V1.2.0A")
	if fs.Status != StatusNotUploaded || fs.StatusKey != StatusKeyNotUploaded || fs.StatusText != StatusNotUploaded {
		t.Fatalf("not-uploaded row = status %q key %q text %q, want 未上传 / not_uploaded / 未上传",
			fs.Status, fs.StatusKey, fs.StatusText)
	}

	// Has extras after upload (§5 verify finds a remote extra).
	fx2 := newFixture(t)
	t.Setenv("JFROG_STUB_EXTRA_FILE", "vr-test-repo/V1.2.0A/多余.tmp")
	task, _, err := startLayer(t, fx2.mgr, "alice", "127.0.0.1", testLayerRel, LayerStartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, fx2.mgr, task.ID, StateDone, StateDoneWithExtras)
	fs = statusOf(t, fx2.mgr, testLayerRel, "V1.2.0A")
	if fs.Status != StatusHasExtras {
		t.Fatalf("internal status = %q, want %q", fs.Status, StatusHasExtras)
	}
	if fs.StatusKey != StatusKeyHasExtras {
		t.Fatalf("status_key = %q, want %q", fs.StatusKey, StatusKeyHasExtras)
	}
	if fs.StatusText != "有清单外文件" {
		t.Fatalf("status_text = %q, want 有清单外文件", fs.StatusText)
	}
	raw, err := json.Marshal(fs)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"status_key":"extra"`, `"status_text":"有清单外文件"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("wire JSON %s missing %s", raw, want)
		}
	}
	// 0.8.4: the legacy status field is gone
	// from the wire. ("status":" would also match a re-added
	// field; "status_key"/"status_text" do not contain it.)
	if strings.Contains(string(raw), `"status":"`) {
		t.Errorf("wire JSON %s still carries the dropped legacy status field", raw)
	}
	// The clean sibling folder uploaded in the same task.
	fsB := statusOf(t, fx2.mgr, testLayerRel, "V1.2.0B")
	if fsB.Status != StatusUploaded || fsB.StatusKey != StatusKeyUploaded || fsB.StatusText != StatusUploaded {
		t.Fatalf("uploaded row = status %q key %q text %q, want 已上传 / uploaded / 已上传",
			fsB.Status, fsB.StatusKey, fsB.StatusText)
	}
}

// The history ("上次结果") wording for an extras outcome also
// comes from the copy table.
func TestV083OutcomeTextExtrasUsesCopyTable(t *testing.T) {
	if got := outcomeText(OutcomeHasExtras); got != "上次结果：有清单外文件" {
		t.Fatalf("outcomeText(has_extras) = %q, want 上次结果：有清单外文件", got)
	}
}
