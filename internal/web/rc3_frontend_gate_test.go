package web

// rc3 frontend gate (rc2 incremental review, items 1+2):
// the server half of the reservation fixes is pinned by
// rc3_reserve_test.go; this gate pins the upload.js contracts
// the browser behaviour depends on, so a future edit cannot
// silently drop them:
//
//   - releaseUpload releases a never-started file's declaration
//     per file via /api/space/reserve/drop (not only via an
//     upload-session abort, which a never-started file lacks).
//   - While a transfer runs (hashing and sending are one pass
//     now, no separate hash phase), run() in
//     web/src/lib/transfer/index.ts stamps its reservation via
//     /api/space/reserve/touch on a setInterval and clears it in
//     finally — a pause or a slow server may send no chunks for
//     a long time (§14.3 renewal-by-any-progress).
//   - An init refused because the reservation idled out is
//     recovered ONCE: re-reserve this file, retry init; a space
//     refusal from the re-reserve surfaces as handled (the
//     over-limit treatment stands), never as 「上传失败」.
//   - reserveFor's network-fallback branch clears any stale
//     session id, so an ad-hoc retry inits session-less (the
//     server then opens its implicit reservation) instead of
//     resending a dead id.
//
// 0.8.2 note: the re-reserve trigger moved from matching the
// server's refusal text to branching on the session_not_found
// error code (S5-6: frontends branch on codes, never on
// Chinese substrings). The gate pins the code trigger now;
// the walk's rc3-expiry stub answers 404 + session_not_found
// and the recovery is verified end-to-end there.
//
// The browser behaviour itself is verified by the rc walk
// (tools/walk/rc3-expiry.js) and a Node harness execution; this
// scanner is a pure function over the source body so the
// negative-control test can feed it mutated sources and prove
// the gate bites.

import (
	"strings"
	"testing"
)

// rc3FrontendViolations reports every way src breaks the rc3
// reservation-recovery contracts.
func rc3FrontendViolations(src, transferSrc string) []string {
	var out []string

	if body, ok := jsFuncBody(src, "releaseUpload"); !ok {
		out = append(out, "releaseUpload body not found")
	} else {
		if !strings.Contains(body, "/api/upload/abort") {
			out = append(out, "releaseUpload must keep the upload-session abort path")
		}
		if !strings.Contains(body, "/api/space/reserve/drop") {
			out = append(out, "releaseUpload must drop a never-started file's declaration via /api/space/reserve/drop")
		}
		if !strings.Contains(body, "it.spaceSession") {
			out = append(out, "releaseUpload's drop branch must key on the item's spaceSession")
		}
	}

	if body, ok := jsFuncBody(src, "uploadOne"); !ok {
		out = append(out, "uploadOne body not found")
	} else {
		if !strings.Contains(body, "initWithRetry") || !strings.Contains(body, "reserveFor([it])") {
			out = append(out, "uploadOne must re-reserve once and retry init after a reservation-expiry refusal (initWithRetry)")
		}
		// Trigger shape: rc3 keyed on the server's refusal
		// TEXT; the 0.8.2 error-code batch (S5-6: frontends
		// branch on codes, never on Chinese substrings) moved
		// the trigger to the session_not_found error code —
		// the server still sends the same refusal text, the
		// frontend no longer matches on it.
		if !strings.Contains(body, `"session_not_found"`) {
			out = append(out, "the re-reserve retry must trigger on the server's session_not_found error code")
		}
		if !strings.Contains(body, "reReserveTried") {
			out = append(out, "the re-reserve retry must be bounded to once per item (reReserveTried)")
		}
		if !strings.Contains(body, "err.handled") || !strings.Contains(body, "handled.handled = true") {
			out = append(out, "a refused re-reserve must surface as handled so the generic failure path keeps the over-limit treatment")
		}
	}

	if body, ok := jsFuncBody(transferSrc, "run"); !ok {
		out = append(out, "transfer run() body not found")
	} else {
		if !strings.Contains(body, "/api/space/reserve/touch") || !strings.Contains(body, "setInterval") {
			out = append(out, "transfer run() must keep the reservation alive (touch keep-alive interval)")
		}
		if !strings.Contains(body, "clearInterval") {
			out = append(out, "transfer run() must clear the keep-alive in finally (clearInterval)")
		}
	}

	if body, ok := jsFuncBody(src, "reserveFor"); !ok {
		out = append(out, "reserveFor body not found")
	} else {
		if !strings.Contains(body, `it.spaceSession = "";`) {
			out = append(out, "reserveFor's fallback branch must clear stale session ids so retries init session-less")
		}
	}
	return out
}

func TestRC3FrontendGate(t *testing.T) {
	src := readWebAsset(t, "static", "upload.js")
	transfer := readWebAsset(t, "src", "lib", "transfer", "index.ts")
	if v := rc3FrontendViolations(src, transfer); len(v) > 0 {
		t.Fatalf("rc3 frontend contract violations:\n%s", strings.Join(v, "\n"))
	}
}

func TestRC3FrontendGateNegativeControl(t *testing.T) {
	good := `
function releaseUpload(it) {
  if (it.uploadId) {
    postJSON("/api/upload/abort", { upload_id: uid }).catch(function () {});
    return;
  }
  if (it.spaceSession) {
    var sid = it.spaceSession;
    postJSON("/api/space/reserve/drop", { session_id: sid, target: it.target }).catch(function () {});
  }
}
function reserveFor(list) {
  return postJSON("/api/space/reserve", { files: files }).then(function (resp) {
    return true;
  }, function (err) {
    list.forEach(function (it) { it.holdStart = false; it.spaceSession = ""; });
    return true;
  });
}
function uploadOne(it) {
  function initWithRetry() {
    return doInit().catch(function (err) {
      var expired = code(err) === "session_not_found" && it.spaceSession;
      if (!expired || it.reReserveTried) throw err;
      it.reReserveTried = true;
      return reserveFor([it]).then(function (ok) {
        if (!ok) { var handled = new Error("x"); handled.handled = true; throw handled; }
        return doInit();
      });
    });
  }
  return initWithRetry().catch(function (err) { if (err.handled) return; });
}
`
	transferGood := `
async function run(overwrite) {
  const touch = setInterval(() => {
    if (spaceSession) postJSON("/api/space/reserve/touch", o.csrf, { session_id: spaceSession }).catch(() => undefined);
  }, TOUCH_MS);
  try { return await open(); } finally { clearInterval(touch); }
}
`
	if v := rc3FrontendViolations(good, transferGood); len(v) > 0 {
		t.Fatalf("compliant source flagged: %v", v)
	}
	breaks := []struct {
		name string
		mut  func(string) string // mutates upload.js source
		tmut func(string) string // mutates transfer source
	}{
		{"drop branch removed", func(s string) string {
			return strings.Replace(s, "/api/space/reserve/drop", "/api/space/reserve/nope", 1)
		}, nil},
		{"keep-alive removed", nil, func(s string) string {
			return strings.Replace(s, "/api/space/reserve/touch", "/api/space/reserve/nope", 1)
		}},
		{"keep-alive clear removed", nil, func(s string) string {
			return strings.Replace(s, "clearInterval(touch)", "void touch", 1)
		}},
		{"re-reserve removed", func(s string) string {
			return strings.Replace(s, "reserveFor([it])", "reserveFor([])", 1)
		}, nil},
		{"expiry code trigger removed", func(s string) string {
			return strings.Replace(s, `"session_not_found"`, `"some_other_code"`, 1)
		}, nil},
		{"handled flag removed", func(s string) string {
			return strings.Replace(s, "handled.handled = true", "handled.handled = false", 1)
		}, nil},
		{"stale-session clear removed", func(s string) string {
			return strings.Replace(s, `it.spaceSession = "";`, `it.spaceSession = "x";`, 1)
		}, nil},
	}
	for _, b := range breaks {
		src, tr := good, transferGood
		if b.mut != nil {
			src = b.mut(src)
		}
		if b.tmut != nil {
			tr = b.tmut(tr)
		}
		if v := rc3FrontendViolations(src, tr); len(v) == 0 {
			t.Fatalf("negative control %q passed the gate — the gate does not bite", b.name)
		}
	}
}
