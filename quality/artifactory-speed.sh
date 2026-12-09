#!/usr/bin/env bash
# G-B: four scenarios, candidate red in >=1 = gate proven.
#  1 dedupe: same warm container, same 600MB file, new path per version
#    (0.8.6 CLI checksum-deploy hits; rc2 HTTP re-uploads -> expected red)
#  2 100 small files + netem delay
#  3 HTTP_PROXY set (proxy log counts who actually uses it)
#  4 stop via browser button is asserted in G-A smoke (POST /api/jfrog/stop 200)
set -uo pipefail
BASE_REF="${BASE_REF:-v0.8.6}"; TARGET_REF="${TARGET_REF:-v0.9.0-rc2}"; BIG_MB="${BIG_MB:-600}"
OUT="$(mkdir -p "${SPEED_OUT:-speed-artifacts}" && cd "${SPEED_OUT:-speed-artifacts}" && pwd)"
NETEM_DELAY="${NETEM_DELAY:-15ms}"; NETEM_RATE="${NETEM_RATE:-100mbit}"
cleanup(){ sudo tc qdisc del dev lo root 2>/dev/null || true; docker rm -f vr-gb-artifactory >/dev/null 2>&1 || true; [ -n "${PROXY_PID:-}" ] && kill "$PROXY_PID" 2>/dev/null || true; }
trap cleanup EXIT
sudo tc qdisc del dev lo root 2>/dev/null || true
sudo tc qdisc add dev lo root netem delay "$NETEM_DELAY" rate "$NETEM_RATE"
echo "G-B netem delay $NETEM_DELAY rate $NETEM_RATE"
export GB_CONTAINER_NAME=vr-gb-artifactory GB_KEEP_CONTAINER=1 GB_UPLOADER_PASS="GbDemoPass123!"
export GB_BIG_FILE="$OUT/big-sample.bin"
run() { # ref tag extra-env...
  local ref="$1" tag="$2"; shift 2
  git worktree add --force "/tmp/vr-$tag" "$ref" >/dev/null 2>&1 || true
  echo "=== G-B $tag $ref ==="
  env VR_SRC_DIR="/tmp/vr-$tag" E2E_OUT_DIR="$OUT/$tag" "$@" bash scripts/e2e/run_e2e_ci.sh > "$OUT/$tag.log" 2>&1
  local rc=$?; tail -15 "$OUT/$tag.log"
  echo "$tag exit=$rc upload_seconds=$(cat "$OUT/$tag/upload-seconds.txt" 2>/dev/null || echo NA)"
  return $rc
}
secs(){ cat "$OUT/$1/upload-seconds.txt" 2>/dev/null || echo 0; }
RED=0
# Scenario 1: warmup with base (creates container + checksum), then same file new paths
run "$BASE_REF" warm BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-warm"; WARM_RC=$?
# Scenario 0: 600MB first cold upload, distinct content per side (no dedupe hit)
run "$TARGET_REF" cold-target BIG_MB="$BIG_MB" GB_BIG_VARIANT=cold-target GB_LAYER_SUFFIX="-cold-target"; CT_RC=$?
echo "scenario0 cold600: base=$(secs warm)s target=$(secs cold-target)s"
python3 -c "import sys;b,t=$(secs warm),$(secs cold-target);print(f'scenario0 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario0 RED"; RED=1; } || echo "scenario0 not red"
run "$BASE_REF" dedupe-base BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-dedupe-base"; DB_RC=$?
run "$TARGET_REF" dedupe-target BIG_MB="$BIG_MB" GB_LAYER_SUFFIX="-dedupe-target"; DT_RC=$?
echo "scenario1 dedupe: base=$(secs dedupe-base)s target=$(secs dedupe-target)s"
python3 -c "import sys;b,t=$(secs dedupe-base),$(secs dedupe-target);print(f'scenario1 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario1 RED (candidate >1.2x)"; RED=1; } || echo "scenario1 not red"
# Scenario 2: 100 small files + delay (no big file)
run "$BASE_REF" small-base BIG_MB= GB_SMALL_N=100 GB_LAYER_SUFFIX="-small-base"; SB_RC=$?
run "$TARGET_REF" small-target BIG_MB= GB_SMALL_N=100 GB_LAYER_SUFFIX="-small-target"; ST_RC=$?
echo "scenario2 small100: base=$(secs small-base)s target=$(secs small-target)s"
python3 -c "import sys;b,t=$(secs small-base),$(secs small-target);print(f'scenario2 ratio={t/b:.2f}x' if b else 'no base');sys.exit(0 if b and t>b*1.2 else 1)" && { echo "scenario2 RED"; RED=1; } || echo "scenario2 not red"
# Scenario 3: HTTP_PROXY via local forward proxy; Artifactory via host IP so proxy applies
HOST_IP="$(hostname -I | awk '{print $1}')"
grep -q artifactory.local /etc/hosts || echo "$HOST_IP artifactory.local" | sudo tee -a /etc/hosts >/dev/null
python3 quality/gb-proxy.py 18081 "$OUT/proxy.log" & PROXY_PID=$!
sleep 1
run "$BASE_REF" proxy-base BIG_MB= GB_PROXY="http://127.0.0.1:18081" GB_ART_HOST="artifactory.local" GB_LAYER_SUFFIX="-proxy-base"; PB_RC=$?
PB_LINES=$(grep -c ":${ARTIFACTORY_PORT:-8082}" "$OUT/proxy.log" 2>/dev/null || true); : > "$OUT/proxy.log"
run "$TARGET_REF" proxy-target BIG_MB= GB_PROXY="http://127.0.0.1:18081" GB_ART_HOST="artifactory.local" GB_LAYER_SUFFIX="-proxy-target"; PT_RC=$?
PT_LINES=$(grep -c ":${ARTIFACTORY_PORT:-8082}" "$OUT/proxy.log" 2>/dev/null || true)
echo "scenario3 proxy requests: base=$PB_LINES target=$PT_LINES (target 0 = ignores HTTP_PROXY)"
[ "$PB_LINES" -eq 0 ] && { echo "scenario3 FAIL: proxy counter broken (base=0)"; RED=1; }
[ "$PB_LINES" -gt 0 ] && [ "$PT_LINES" -eq 0 ] && { echo "scenario3 RED (candidate ignores proxy)"; RED=1; }
# Scenario 4 is in G-A; here keep API stop check as extra evidence
run "$TARGET_REF" stop BIG_MB="$BIG_MB" GB_STOP_CHECK=1 GB_LAYER_SUFFIX="-stop"; STOP_RC=$?
echo "stop-check exit=$STOP_RC $(cat "$OUT/stop/stop-check.txt" 2>/dev/null)"
{
 echo "| scenario | base s | target s |"
 echo "|---|---|---|"
 echo "| cold600 | $(secs warm) | $(secs cold-target) |"
 echo "| dedupe600 | $(secs dedupe-base) | $(secs dedupe-target) |"
 echo "| small100 | $(secs small-base) | $(secs small-target) |"
 echo "| proxy reqs | $PB_LINES | $PT_LINES |"
} | tee "$OUT/speed-table.md"
echo "chain rcs warm=$WARM_RC cold=$CT_RC dedupe=$DB_RC/$DT_RC small=$SB_RC/$ST_RC proxy=$PB_RC/$PT_RC stop=$STOP_RC"
FAIL=0
for rc in "$WARM_RC" "$CT_RC" "$DB_RC" "$DT_RC" "$SB_RC" "$ST_RC" "$PB_RC" "$PT_RC" "$STOP_RC"; do [ "$rc" = 0 ] || FAIL=1; done
for t in cold-target dedupe-base dedupe-target small-base small-target; do [ "$(secs $t)" -gt 0 ] 2>/dev/null || FAIL=1; done
if [ "$FAIL" = 1 ]; then echo "G-B FAIL: scenario chain failed (not note-only, not PASS)"; exit 1; fi
# Gate verdict for known-bad candidate: red in >=1 scenario = gate proven (exit 1 = red as designed)
if [ "$RED" = 1 ]; then echo "G-B RED: candidate caught in >=1 scenario (gate proven)"; exit 1; fi
echo "G-B PASS: candidate not caught"; exit 0
