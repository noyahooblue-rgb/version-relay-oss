package web

// M5 rewalk2 regression gate: the in-queue duplicate verdict
// and the batch's small frontend items.
//
// Root cause of the rewalk2 N2 duplicate finding: adding the
// exact same file to the same target twice — in two sequential
// adds or twice in one batch — produced no 「已拦截」. The
// server precheck cannot see it (across batches the first copy
// has not landed yet, so the disk still judges "replaceable";
// within one request its dedupe only folds same-name targets
// whose strings DIFFER), and enqueueBatch never consulted the
// queue it already held. §9 rules same-name queue conflicts
// are refused, never merged.
//
// The contract this gate pins (upload.js):
//   - pendingByTarget finds an earlier item with the exact
//     same target in a non-terminal state; the terminal states
//     done / skipped / blocked / failed release the target.
//   - enqueueBatch stamps dupOf on a repeated add and excludes
//     dup items from the targets sent to the server precheck.
//   - Both verdict paths (precheck success AND the precheck-
//     unavailable fallback) route dup items to
//     blockAsQueueDuplicate: state blocked, cap 「已拦截」,
//     reason 「队列中已有同名项」.
//
// The browser behaviour itself is verified by re-walk; this
// gate pins the source-level contract so a future edit cannot
// silently drop the mechanism. The scanner is a pure function
// over the source body so the negative-control test can feed
// it mutated sources and prove the gate bites.
//
// Small items pinned in the second test: the shared head
// carries an inline-SVG favicon (no more /favicon.ico 404),
// the mkdir dialog no longer carries the stale
// English-only placeholder and branches its hint by level,
// and the queue item's target line spans the content columns
// instead of wrapping inside the 32px icon column.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// jsFuncBody extracts the body of `function name(...) { ... }`
// by brace matching. The pinned functions contain no braces
// inside string literals, so plain counting is exact here.
func jsFuncBody(src, name string) (string, bool) {
	at := strings.Index(src, "function "+name+"(")
	if at < 0 {
		return "", false
	}
	open := strings.Index(src[at:], "{")
	if open < 0 {
		return "", false
	}
	start := at + open
	depth := 0
	for i := start; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : i+1], true
			}
		}
	}
	return "", false
}

// queueDupViolations reports every way src breaks the
// in-queue duplicate contract.
func queueDupViolations(src string) []string {
	var out []string
	need := []struct{ needle, what string }{
		{"function pendingByTarget(", "upload.js must define pendingByTarget, the in-queue duplicate lookup"},
		{"function blockAsQueueDuplicate(", "upload.js must define blockAsQueueDuplicate, the duplicate verdict"},
		{"队列中已有同名项", "the duplicate verdict must give the reason 「队列中已有同名项」"},
		{"it.dupOf = dup.id", "enqueueBatch must stamp dupOf on a repeated add"},
		{"return !it.dupOf", "the server precheck targets must exclude queue duplicates"},
	}
	for _, n := range need {
		if !strings.Contains(src, n.needle) {
			out = append(out, n.what+" (missing: "+n.needle+")")
		}
	}
	if body, ok := jsFuncBody(src, "pendingByTarget"); !ok {
		out = append(out, "pendingByTarget body not found")
	} else {
		if !strings.Contains(body, "it.target !== target") {
			out = append(out, "pendingByTarget must compare the exact target string")
		}
		// Terminal-state evidence: the original shape compares
		// the state literals inline; the 0.8.2 UI p2 rewrite
		// delegates to isTerminal(), backed by a TERMINAL table
		// in the same file. Accept either shape, but the four
		// contract states must be provably terminal in the
		// shape actually used.
		evidence := body
		if strings.Contains(body, "isTerminal(") {
			if at := strings.Index(src, "TERMINAL = {"); at >= 0 {
				if end := strings.Index(src[at:], "}"); end >= 0 {
					evidence += "\n" + src[at:at+end+1]
				}
			}
		}
		flat := strings.ReplaceAll(evidence, " ", "")
		for _, st := range []string{"done", "skipped", "blocked", "failed"} {
			if !strings.Contains(evidence, `"`+st+`"`) && !strings.Contains(flat, st+":1") && !strings.Contains(flat, st+":true") {
				out = append(out, "pendingByTarget must treat terminal state "+st+" as releasing the target")
			}
		}
	}
	if body, ok := jsFuncBody(src, "blockAsQueueDuplicate"); !ok {
		out = append(out, "blockAsQueueDuplicate body not found")
	} else {
		if !strings.Contains(body, `"blocked"`) || !strings.Contains(body, "已拦截") {
			out = append(out, "blockAsQueueDuplicate must set state blocked with cap 「已拦截」")
		}
	}
	// Both verdict paths — the precheck response handler and
	// the precheck-unavailable fallback — must consult dupOf.
	if n := strings.Count(src, "if (it.dupOf) { blockAsQueueDuplicate(it);"); n < 2 {
		out = append(out, "both the precheck handler and its fallback must route dupOf items to blockAsQueueDuplicate")
	}
	return out
}

func readWebAsset(t *testing.T, parts ...string) string {
	t.Helper()
	staticDir, _ := webAssetDirs(t)
	root := filepath.Dir(staticDir) // web/
	body, err := os.ReadFile(filepath.Join(append([]string{root}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestM5Fix3QueueDuplicateGate is the gate itself: the shipped
// upload.js must carry the duplicate mechanism.
func TestM5Fix3QueueDuplicateGate(t *testing.T) {
	src := readWebAsset(t, "static", "upload.js")
	if v := queueDupViolations(src); len(v) > 0 {
		t.Fatalf("in-queue duplicate contract violations:\n%s", strings.Join(v, "\n"))
	}
}

// TestM5Fix3QueueDuplicateGateNegativeControl feeds mutated
// sources to the scanner and proves each break is reported,
// while the compliant shape passes.
func TestM5Fix3QueueDuplicateGateNegativeControl(t *testing.T) {
	good := `
function pendingByTarget(target) {
  for (var i = 0; i < items.length; i++) {
    var it = items[i];
    if (it.target !== target) continue;
    if (it.state === "done" || it.state === "skipped" ||
        it.state === "blocked" || it.state === "failed") continue;
    return it;
  }
  return null;
}
function blockAsQueueDuplicate(it) {
  it.state = "blocked";
  setCap(it, "danger", "已拦截");
  setStage(it, "队列中已有同名项，不会重复上传");
}
var dup = pendingByTarget(target);
if (dup) it.dupOf = dup.id;
var targets = fresh.filter(function (it) { return !it.dupOf; });
fresh.forEach(function (it) {
  if (it.dupOf) { blockAsQueueDuplicate(it); return; }
});
fresh.forEach(function (it) {
  if (it.dupOf) { blockAsQueueDuplicate(it); return; }
});
`
	if v := queueDupViolations(good); len(v) > 0 {
		t.Fatalf("gate flagged a compliant source:\n%s", strings.Join(v, "\n"))
	}
	mutations := map[string]string{
		"no dupOf stamping":   strings.Replace(good, "it.dupOf = dup.id;", "it.dupOf = 0;", 1),
		"dupes prechecked":    strings.Replace(good, "return !it.dupOf", "return true", 1),
		"one verdict path":    strings.Replace(good, "if (it.dupOf) { blockAsQueueDuplicate(it);", "if (false) { blockAsQueueDuplicate(it);", 1),
		"no terminal release": strings.Replace(good, `|| it.state === "failed"`, "", 1),
		"wrong reason":        strings.Replace(good, "队列中已有同名项", "重复了", 1),
	}
	for name, src := range mutations {
		if v := queueDupViolations(src); len(v) == 0 {
			t.Fatalf("gate missed mutation %q", name)
		}
	}
	// The 0.8.2 shape: pendingByTarget delegates to a TERMINAL
	// table via isTerminal(). The compliant table shape must
	// pass, and dropping a state from the table must bite.
	goodTable := strings.Replace(good, `    if (it.state === "done" || it.state === "skipped" ||
        it.state === "blocked" || it.state === "failed") continue;`,
		`    if (isTerminal(it.state)) continue;`, 1) +
		"\nvar TERMINAL = { done: 1, skipped: 1, blocked: 1, failed: 1 };\n"
	if v := queueDupViolations(goodTable); len(v) > 0 {
		t.Fatalf("gate flagged the TERMINAL-table shape:\\n%s", strings.Join(v, "\\n"))
	}
	dropped := strings.Replace(goodTable, "failed: 1", "failed: 0", 1)
	if v := queueDupViolations(dropped); len(v) == 0 {
		t.Fatal("gate missed a TERMINAL table that drops the failed state")
	}
}

// TestM5Fix3SmallItemsGate pins the batch's three small items.
func TestM5Fix3SmallItemsGate(t *testing.T) {
	partials := readWebAsset(t, "templates", "partials.html")
	if !strings.Contains(partials, `<link rel="icon"`) || !strings.Contains(partials, "data:image/svg+xml") {
		t.Fatal("shared head must carry an inline-SVG favicon link (pages 404'd on /favicon.ico)")
	}
	browse := readWebAsset(t, "static", "browse.js")
	if strings.Contains(browse, "只能用英文、数字、. _ -") {
		t.Fatal("mkdir dialog still carries the stale English-only placeholder; the server accepts Chinese names")
	}
	if !strings.Contains(browse, "dirDepth === 2") || !strings.Contains(browse, "正式版本 或 功能版本") {
		t.Fatal("mkdir dialog must branch its name hint by level (type layer vs general)")
	}
	css := readWebAsset(t, "static", "app.css")
	at := strings.Index(css, ".qitem .ds {")
	if at < 0 {
		t.Fatal(".qitem .ds rule not found")
	}
	end := strings.Index(css[at:], "}")
	if end < 0 {
		t.Fatal(".qitem .ds rule not closed")
	}
	rule := css[at : at+end]
	if !strings.Contains(rule, "grid-column: 2 / 4") || !strings.Contains(rule, "overflow-wrap: anywhere") {
		t.Fatalf("queue target line must span the content columns and wrap anywhere, got: %s", rule)
	}
}
