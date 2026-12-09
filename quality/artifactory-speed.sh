#!/usr/bin/env bash
# G-B: four scenarios, candidate red in >=1 = gate proven.
#  1 dedupe: same warm container, same 600MB file, new path per version
#    (0.8.6 CLI checksum-deploy hits; rc2 HTTP re-uploads -> expected red)
#  2 100 small files + netem delay
#  3 HTTP_PROXY set (proxy log counts who actually uses it)
#  4 stop via browser button is asserted in G-A smoke (POST /api/jfrog/stop 200)
#
# Modes (GB_BASELINE):
#  compare (default) - base vs candidate, 1.2x red line on the timed
#    scenarios. Needs BASE_REF (the previous release) in this clone,
#    which only the private repository has: run it locally there
#    (quality/README.md, "Baseline comparison").
#  skip - public CI: candidate scenarios only, each must pass; the
#    comparison is recorded as SKIPPED (not passed) in the output,
#    in baseline-skip.md and as a CI warning.
set -uo pipefail
GB_BASELINE="${GB_BASELINE:-compare}"
BASE_REF="${BASE_REF:-v0.8.6}"; TARGET_REF="${TARGET_REF:-v0.9.0-rc2}"; BIG_MB="${BIG_MB:-600}"
OUT="$(mkdir -p "${SPEED_OUT:-speed-artifacts}" && cd "${SPEED_OUT:-speed-artifacts}" && pwd)"
NETEM_DELAY="${NETEM_DELAY:-15ms}"; NETEM_RATE="${NETEM_RATE:-100mbit}"
SKIP_MSG="基线对比在私有仓本机跑: G-B base-vs-candidate comparison (1.2x red line) is not run in public CI; see quality/README.md (Baseline comparison)."

# Refs first, before anything touches the machine: a missing ref is a
# failure with its name, never a silently skipped scenario.
case "$GB_BASELINE" in
  compare|skip) ;;
  *) echo "G-B FAIL: GB_BASELINE must be compare or skip (got '$GB_BASELINE')"; exit 1 ;;
esac
ref_ok(){ git rev-parse --verify --quiet "$1^{commit}" >/dev/null; }
ref_ok "$TARGET_REF" || { echo "G-B FAIL: target ref '$TARGET_REF' not found in this clone"; exit 1; }
if [ "$GB_BASELINE" = compare ]; then
  ref_ok "$BASE_REF" || { echo "G-B FAIL: baseline ref '$BASE_REF' not found in this clone. The comparison against the previous release runs locally (quality/README.md); the public CI uses GB_BASELINE=skip."; exit 1; }
else
  echo "G-B SKIP baseline comparison: $SKIP_MSG"
  [ -n "${GITHUB_ACTIONS:-}" ] && echo "::warning title=G-B baseline comparison skipped::$SKIP_MSG"
  printf '# G-B baseline comparison: SKIPPED (not passed)\n\n%s\n\nCandidate: %s\n' "$SKIP_MSG" "$TARGET_REF" > "$OUT/baseline-skip.md"
fi

cleanup(){ sudo tc qdisc del dev lo root 2>/dev/null || true; docker rm -f vr-gb-artifactory >/dev/null 2>&1 || true; [ -n "${PROXY_PID:-}" ] && kill "$PROXY_PID" 2>/dev/null || true; }
trap cleanup EXIT
sudo tc qdisc del dev lo root 2>/dev/null || true
sudo tc qdisc add dev lo root netem delay "$NETEM_DELAY" rate "$NETEM_RATE"
echo "G-B netem delay $NETEM_DELAY rate $NETEM_RATE mode $GB_BASELINE"
export GB_CONTAINER_NAME=vr-gb-artifactory GB_KEEP_CONTAINER=1 GB_UPLOADER_PASS="GbDemoPass123!"
export GB_BIG_FILE="$OUT/big-sample.bin"
worktree(){ # ref dir: a fresh detached worktree, or a failure
  local ref="$1" dir="$2"
  if git worktree list --porcelain | grep -qx "worktree $dir"; then git worktree remove --force "$dir" || return 1; fi
  git worktree add --detach "$dir" "$ref" >/dev/null
}
run() { # ref tag extra-env...
  local ref="$1" tag="$2"; shift 2
  echo "=== G-B $tag $ref ==="
  if ! worktree "$ref" "/tmp/vr-$tag"; then echo "$tag exit=1 (cannot create worktree /tmp/vr-$tag for $ref)"; return 1; fi
  env VR_SRC_DIR="/tmp/vr-$tag" E2E_OUT_DIR="$OUT/$tag" "$@" bash scripts/e2e/run_e2e_ci.sh > "$OUT/$tag.log" 2>&1
  local rc=$?; tail -15 "$OUT/$tag.log"
  echo "$tag exit=$rc upload_seconds=$(cat "$OUT/$tag/upload-seconds.txt" 2>/dev/null || echo NA)"
  return $rc
}
secs(){ cat "$OUT/$1/upload-seconds.txt" 2>/dev/null || echo 0; }
skipped(){ echo "scenario$1 $2: base=SKIPPED target=$(secs "$3")s (基线对比在私有仓本机跑)"; }
RED=0
WARM_RC=0; DB_RC=0; SB_RC=0; PB_RC=0
if [ "$GB_BASELINE" = compare ]; then
  # Scenario 1: warmup with base (creates container + checksum), then same file new paths
  run "$BASE_REF" warm BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-warm"; WARM_RC=$?
fi
# Scenario 0: 600MB first cold upload, distinct content per side (no dedupe hit)
run "$TARGET_REF" cold-target BIG_MB="$BIG_MB" GB_BIG_VARIANT=cold-target GB_LAYER_SUFFIX="-cold-target"; CT_RC=$?
if [ "$GB_BASELINE" = compare ]; then
  echo "scenario0 cold600: base=$(secs warm)s target=$(secs cold-target)s"
  python3 -c "import sys;b,t=$(secs warm),$(secs cold-target);print(f'scenario0 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario0 RED"; RED=1; } || echo "scenario0 not red"
  run "$BASE_REF" dedupe-base BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-dedupe-base"; DB_RC=$?
else skipped 0 cold600 cold-target; fi
run "$TARGET_REF" dedupe-target BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-dedupe-target"; DT_RC=$?
if [ "$GB_BASELINE" = compare ]; then
  echo "scenario1 dedupe: base=$(secs dedupe-base)s target=$(secs dedupe-target)s"
  python3 -c "import sys;b,t=$(secs dedupe-base),$(secs dedupe-target);print(f'scenario1 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario1 RED (candidate >1.2x)"; RED=1; } || echo "scenario1 not red"
  # Scenario 2: 100 small files + delay (no big file)
  run "$BASE_REF" small-base BIG_MB= GB_SMALL_N=100 GB_LAYER_SUFFIX="-small-base"; SB_RC=$?
else skipped 1 dedupe dedupe-target; fi
run "$TARGET_REF" small-target BIG_MB= GB_SMALL_N=100 GB_LAYER_SUFFIX="-small-target"; ST_RC=$?
if [ "$GB_BASELINE" = compare ]; then
  echo "scenario2 small100: base=$(secs small-base)s target=$(secs small-target)s"
  python3 -c "import sys;b,t=$(secs small-base),$(secs small-target);print(f'scenario2 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario2 RED"; RED=1; } || echo "scenario2 not red"
else skipped 2 small100 small-target; fi
# Scenario 3: HTTP_PROXY via local forward proxy; Artifactory via host IP so proxy applies
HOST_IP="$(hostname -I | awk '{print $1}')"
grep -q artifactory.local /etc/hosts || echo "$HOST_IP artifactory.local" | sudo tee -a /etc/hosts >/dev/null
python3 quality/gb-proxy.py 18081 "$OUT/proxy.log" & PROXY_PID=$!
sleep 1
PB_LINES=SKIPPED
if [ "$GB_BASELINE" = compare ]; then
  run "$BASE_REF" proxy-base BIG_MB= GB_PROXY="http://127.0.0.1:18081" GB_ART_HOST="artifactory.local" GB_LAYER_SUFFIX="-proxy-base"; PB_RC=$?
  PB_LINES=$(grep -c ":${ARTIFACTORY_PORT:-8082}" "$OUT/proxy.log" 2>/dev/null || true); : > "$OUT/proxy.log"
fi
run "$TARGET_REF" proxy-target BIG_MB= GB_PROXY="http://127.0.0.1:18081" GB_ART_HOST="artifactory.local" GB_LAYER_SUFFIX="-proxy-target"; PT_RC=$?
PT_LINES=$(grep -c ":${ARTIFACTORY_PORT:-8082}" "$OUT/proxy.log" 2>/dev/null || true)
echo "scenario3 proxy requests: base=$PB_LINES target=$PT_LINES (target 0 = ignores HTTP_PROXY)"
if [ "$GB_BASELINE" = compare ]; then
  [ "$PB_LINES" -eq 0 ] && { echo "scenario3 FAIL: proxy counter broken (base=0)"; RED=1; }
  [ "$PB_LINES" -gt 0 ] && [ "$PT_LINES" -eq 0 ] && { echo "scenario3 RED (candidate ignores proxy)"; RED=1; }
else
  # The previous release's CLI honours HTTP_PROXY (base>0 in every
  # comparison run), so a candidate with no proxy traffic is red.
  [ "$PT_LINES" -eq 0 ] && { echo "scenario3 RED (candidate ignores proxy)"; RED=1; }
fi
# Scenario 4 is in G-A; here keep API stop check as extra evidence
run "$TARGET_REF" stop BIG_MB="$BIG_MB" GB_STOP_CHECK=1 GB_LAYER_SUFFIX="-stop"; STOP_RC=$?
echo "stop-check exit=$STOP_RC $(cat "$OUT/stop/stop-check.txt" 2>/dev/null)"
bsecs(){ if [ "$GB_BASELINE" = compare ]; then secs "$1"; else echo SKIPPED; fi; }
{
 echo "| scenario | base s | target s |"
 echo "|---|---|---|"
 echo "| cold600 | $(bsecs warm) | $(secs cold-target) |"
 echo "| dedupe600 | $(bsecs dedupe-base) | $(secs dedupe-target) |"
 echo "| small100 | $(bsecs small-base) | $(secs small-target) |"
 echo "| proxy reqs | $PB_LINES | $PT_LINES |"
} | tee "$OUT/speed-table.md"
echo "chain rcs warm=$WARM_RC cold=$CT_RC dedupe=$DB_RC/$DT_RC small=$SB_RC/$ST_RC proxy=$PB_RC/$PT_RC stop=$STOP_RC (mode $GB_BASELINE)"
FAIL=0
for rc in "$WARM_RC" "$CT_RC" "$DB_RC" "$DT_RC" "$SB_RC" "$ST_RC" "$PB_RC" "$PT_RC" "$STOP_RC"; do [ "$rc" = 0 ] || FAIL=1; done
TIMED="cold-target dedupe-target small-target"
[ "$GB_BASELINE" = compare ] && TIMED="cold-target dedupe-base dedupe-target small-base small-target"
for t in $TIMED; do [ "$(secs $t)" -gt 0 ] 2>/dev/null || FAIL=1; done
if [ "$FAIL" = 1 ]; then echo "G-B FAIL: scenario chain failed (not note-only, not PASS)"; exit 1; fi
# Gate verdict for known-bad candidate: red in >=1 scenario = gate proven (exit 1 = red as designed)
if [ "$RED" = 1 ]; then echo "G-B RED: candidate caught in >=1 scenario (gate proven)"; exit 1; fi
if [ "$GB_BASELINE" = skip ]; then echo "G-B PASS (candidate scenarios); baseline comparison SKIPPED, not passed: $SKIP_MSG"; exit 0; fi
echo "G-B PASS: candidate not caught"; exit 0
