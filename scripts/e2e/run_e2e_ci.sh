#!/usr/bin/env bash
# VersionRelay N9-01 Real-Artifactory E2E runner (CI & local Linux/Docker).
#
# Full chain without field dependencies:
#   1. Build version-relay binary & install JFrog CLI v1 (1.39.7)
#   2. Start Artifactory OSS container
#   3. Auto-init local generic repo + Deploy/Read-only account (no delete/overwrite)
#      and save permission-query proof (permission-check.json)
#   4. Generate fictional sample packages (tools/samplepkg/make_sample.py when present)
#   5. Start VersionRelay, run: upload -> seal -> precheck -> JFrog upload -> verify -> recheck
#      then publish_and_delete.py: three versions together, delete and restore on the relay
#   6. Archive run-record.md + permission-check.json + step outputs
#
# G1: Never issues any DELETE request or overwrite parameter to Artifactory.
# G3: 100% fictional data (DEMO-G-APP_V01.1Y_B44.10 / B44.01, demo- prefix).

set -euo pipefail
if [ -n "${GB_PROXY:-}" ]; then export http_proxy="$GB_PROXY" https_proxy="$GB_PROXY" HTTP_PROXY="$GB_PROXY" HTTPS_PROXY="$GB_PROXY" NO_PROXY="127.0.0.1,localhost" no_proxy="127.0.0.1,localhost"; else unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY; fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT_DIR="${E2E_OUT_DIR:-$REPO_ROOT/e2e-artifacts}"
mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)" # absolute before cd into VR_SRC_DIR

WORK="$(mktemp -d)"
CONTAINER_NAME="${GB_CONTAINER_NAME:-vr-e2e-artifactory-$$}"
VR_PID=""

cleanup() {
  if [ -n "$VR_PID" ] && kill -0 "$VR_PID" 2>/dev/null; then
    kill "$VR_PID" 2>/dev/null || true
    wait "$VR_PID" 2>/dev/null || true
  fi
  [ -n "${GB_KEEP_CONTAINER:-}" ] || docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

say() { echo "[$(date -u +%H:%M:%S)] $*"; }

ARTIFACTORY_IMAGE="${ARTIFACTORY_IMAGE:-releases-docker.jfrog.io/jfrog/artifactory-oss:7.77.5}"
ARTIFACTORY_PORT="${ARTIFACTORY_PORT:-8082}"
ARTIFACTORY_URL="http://${GB_ART_HOST:-127.0.0.1}:${ARTIFACTORY_PORT}"
REPO_KEY="vr-e2e-repo"
UPLOADER_USER="vr-e2e-uploader"
# Ephemeral runtime password (never persisted to repo or logs).
UPLOADER_PASS="${GB_UPLOADER_PASS:-E2eDemo$(date +%s)Aa1!}"
VR_PORT="18099"
# Use the runner's non-loopback IPv4 because VersionRelay forbids binding 127.0.0.1 for user IP gates.
VR_HOST_IP="$(hostname -I | awk '{print $1}')"
if [ -z "$VR_HOST_IP" ]; then
  echo "ERROR: could not determine non-loopback IPv4 address" >&2
  exit 1
fi
VR_URL="http://${VR_HOST_IP}:${VR_PORT}"
# G-B proxy scenario: only Artifactory traffic should traverse the proxy;
# the script's own VersionRelay API calls must bypass it.
if [ -n "${GB_PROXY:-}" ]; then export NO_PROXY="${NO_PROXY},${VR_HOST_IP}" no_proxy="${no_proxy},${VR_HOST_IP}"; fi
VR_ADMIN_USER="e2eadmin"
# Ephemeral admin password, generated per run (never persisted to the repository or logs).
VR_ADMIN_PASS="vr-e2e-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')Aa1!"
LAYER="演示项目/DEMO-B44${GB_LAYER_SUFFIX:-}/正式版本"
F1="DEMO-G-APP_V01.1Y_B44.10"
F2="DEMO-G-APP_V01.1Y_B44.01"

say "=== Step 1: Build version-relay and install JFrog CLI v1 (1.39.7) ==="
cd "${VR_SRC_DIR:-$REPO_ROOT}"
CGO_ENABLED=0 go build -trimpath -o "$WORK/version-relay" .
VR_VER="$("$WORK/version-relay" version)"
say "Built: $VR_VER"

JFROG_BIN="$WORK/jfrog"
if [ -n "${JFROG_CLI_PATH:-}" ] && [ -x "${JFROG_CLI_PATH}" ]; then
  cp "$JFROG_CLI_PATH" "$JFROG_BIN"
else
  curl -fsSL "https://releases.jfrog.io/artifactory/jfrog-cli-go/1.39.7/jfrog-cli-linux-amd64/jfrog" -o "$JFROG_BIN"
  chmod +x "$JFROG_BIN"
fi
JFROG_VER="$("$JFROG_BIN" --version)"
say "JFrog CLI: $JFROG_VER"

say "=== Step 2: Start Artifactory OSS container ($ARTIFACTORY_IMAGE) ==="
if docker ps --format '{{.Names}}' | grep -qx "$CONTAINER_NAME"; then say "Reusing warm Artifactory container $CONTAINER_NAME (scenario 1)"; else
docker run -d --name "$CONTAINER_NAME" \
  -p "${ARTIFACTORY_PORT}:8082" \
  -p "127.0.0.1:8081:8081" \
  -e "JF_SHARED_EXTRAJAVAOPTS=-Xms512m -Xmx1536m" \
  "$ARTIFACTORY_IMAGE" >/dev/null
fi

say "=== Step 3: Initialize Artifactory OSS (repo + Deploy/Read-only account) ==="
python3 "$REPO_ROOT/scripts/e2e/init_artifactory_oss.py" \
  --url "$ARTIFACTORY_URL" \
  --repo "$REPO_KEY" \
  --uploader-user "$UPLOADER_USER" \
  --uploader-pass "$UPLOADER_PASS" \
  --perm-name "vr-e2e-deploy-read" \
  --out-json "$OUT_DIR/permission-check.json"

say "=== Step 4: Prepare fictional sample packages ($F1 & $F2) ==="
SAMPLE_DIR="$WORK/samples"
mkdir -p "$SAMPLE_DIR"
SAMPLE_SOURCE="synthetic-fallback"
if [ -f "$REPO_ROOT/tools/samplepkg/make_sample.py" ]; then
  SAMPLE_SOURCE="tools/samplepkg/make_sample.py"
  python3 "$REPO_ROOT/tools/samplepkg/make_sample.py" --verify
  python3 "$REPO_ROOT/tools/samplepkg/make_sample.py" --out "$SAMPLE_DIR"
else
  say "Note: tools/samplepkg/make_sample.py not in branch yet; generating fictional fallback fixtures"
  mkdir -p "$SAMPLE_DIR/$F1/docs" "$SAMPLE_DIR/$F2/docs"
  : > "$SAMPLE_DIR/$F1/0字节文件.txt"
  printf 'DEMO-G-APP B44.10 fictional readme\n' > "$SAMPLE_DIR/$F1/说明 (示例).txt"
  printf 'SELECT 1 FROM demo_table;\n' > "$SAMPLE_DIR/$F1/docs/demo-schema.sql"
  printf 'fake-jar-v1\n' > "$SAMPLE_DIR/$F1/demo-core.jar"
  : > "$SAMPLE_DIR/$F2/0字节文件.txt"
  printf 'DEMO-G-APP B44.01 fictional readme\n' > "$SAMPLE_DIR/$F2/说明 (示例).txt"
  printf 'SELECT 2 FROM demo_table;\n' > "$SAMPLE_DIR/$F2/docs/demo-schema.sql"
  printf 'fake-jar-v2\n' > "$SAMPLE_DIR/$F2/demo-core.jar"
fi

if [ -n "${BIG_MB:-}" ]; then
  say "Adding ${BIG_MB}MB random sample file to $F1"
  if [ -n "${GB_BIG_VARIANT:-}" ]; then dd if=/dev/urandom of="$SAMPLE_DIR/$F1/big-sample.bin" bs=1M count="$BIG_MB" status=none; elif [ -n "${GB_BIG_FILE:-}" ] && [ -f "$GB_BIG_FILE" ]; then cp "$GB_BIG_FILE" "$SAMPLE_DIR/$F1/big-sample.bin"; else dd if=/dev/urandom of="$SAMPLE_DIR/$F1/big-sample.bin" bs=1M count="$BIG_MB" status=none; [ -n "${GB_BIG_FILE:-}" ] && cp "$SAMPLE_DIR/$F1/big-sample.bin" "$GB_BIG_FILE"; fi
fi
if [ -n "${GB_SMALL_N:-}" ]; then say "Adding $GB_SMALL_N small files"; for i in $(seq 1 "$GB_SMALL_N"); do head -c 4096 /dev/urandom > "$SAMPLE_DIR/$F1/small-$i.bin"; done; fi
say "=== Step 5: Configure VersionRelay + JFrog CLI v1 home ==="
VR_ROOT="$WORK/vr-root"
VR_DATA="$WORK/vr-data"
mkdir -p "$VR_ROOT" "$VR_DATA/jfrog-cli-home"

JFROG_CLI_HOME_DIR="$VR_DATA/jfrog-cli-home" "$JFROG_BIN" rt config e2e-server \
  --url="${ARTIFACTORY_URL}/artifactory" \
  --user="$UPLOADER_USER" \
  --password="$UPLOADER_PASS" \
  --interactive=false \
  --enc-password=false >/dev/null

CFG_PATH="$WORK/version-relay.yaml"
cat > "$CFG_PATH" <<EOF
server:
  listen: "${VR_HOST_IP}:${VR_PORT}"
storage:
  root: "${VR_ROOT}"
  data_dir: "${VR_DATA}"
jfrog:
  cli_path: "${JFROG_BIN}"
  repo_name: "${REPO_KEY}"
  server_id: "e2e-server"
EOF

# G-B scenarios share one warm Artifactory container; factory target template
# is repo-only, so every layer would collide on the same remote folder and
# precheck would read consistent/blocked. Give each scenario its own target
# prefix via {批次} (= DEMO-B44<suffix>) when GB_LAYER_SUFFIX is set.
if [ -n "${GB_LAYER_SUFFIX:-}" ]; then
  "$WORK/version-relay" jfrog-target set -config "$CFG_PATH" -default "${REPO_KEY}/{批次}/{类型}/"
fi
printf '%s\n' "$VR_ADMIN_PASS" | "$WORK/version-relay" useradd -config "$CFG_PATH" --password-stdin "$VR_ADMIN_USER"
"$WORK/version-relay" user name -config "$CFG_PATH" "$VR_ADMIN_USER" "E2E管理员"
"$WORK/version-relay" user role -config "$CFG_PATH" "$VR_ADMIN_USER" admin
"$WORK/version-relay" jfrog-ping -config "$CFG_PATH" | tee "$OUT_DIR/jfrog-ping.txt"

say "=== Step 6: Start VersionRelay and run full E2E chain ==="
"$WORK/version-relay" serve -config "$CFG_PATH" >"$OUT_DIR/version-relay.log" 2>&1 &
VR_PID=$!

for _ in $(seq 1 40); do
  if curl -fsS "$VR_URL/api/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
curl -fsS "$VR_URL/api/health" | tee "$OUT_DIR/health.txt"

CJ="$WORK/cookies.txt"
curl -fsS -c "$CJ" -X POST -H "Origin: $VR_URL" \
  --data-urlencode "username=$VR_ADMIN_USER" \
  --data-urlencode "password=$VR_ADMIN_PASS" \
  "$VR_URL/login" >/dev/null
curl -fsS -b "$CJ" "$VR_URL/browse/" -o "$WORK/browse.html"
CSRF="$(grep -oE 'csrf[^A-Za-z0-9_-]{1,4}[A-Za-z0-9_-]{8,}' "$WORK/browse.html" | head -1 | grep -oE '[A-Za-z0-9_-]{8,}$')"
if [ -z "$CSRF" ]; then
  echo "ERROR: failed to obtain CSRF token after login" >&2
  exit 1
fi
AUTH=(-b "$CJ" -H "X-CSRF-Token: $CSRF" -H "Origin: $VR_URL" -H "Content-Type: application/json")

api_post() {
  local endpoint="$1" body="$2" out="$3"
  curl -sS "${AUTH[@]}" -X POST -d "$body" "${VR_URL}${endpoint}" -o "$out" -w "%{http_code}"
}

mkdir_rel() {
  local rel="$1"
  local c
  c="$(api_post /api/mkdir "$(python3 -c 'import json,sys; print(json.dumps({"path":sys.argv[1]}))' "$rel")" "$WORK/mkdir.json")"
  if [ "$c" != "200" ] && [ "$c" != "409" ]; then
    echo "ERROR: mkdir $rel -> http $c: $(cat "$WORK/mkdir.json")" >&2
    exit 1
  fi
}

mkdir_rel "演示项目"
mkdir_rel "演示项目/DEMO-B44${GB_LAYER_SUFFIX:-}"
mkdir_rel "$LAYER"

upload_tree() {
  local local_root="$1" folder_name="$2"
  mkdir_rel "$LAYER/$folder_name"
  while IFS= read -r -d '' f; do
    local rel="${f#"$local_root/"}"
    local parent
    parent="$(dirname "$rel")"
    if [ "$parent" != "." ]; then
      # Ensure nested directories exist.
      local acc="$LAYER/$folder_name"
      IFS='/' read -ra parts <<< "$parent"
      for seg in "${parts[@]}"; do
        acc="$acc/$seg"
        mkdir_rel "$acc"
      done
    fi
    local size sha target init_json uid cs c
    size="$(stat -c%s "$f")"
    sha="$(sha256sum "$f" | cut -d' ' -f1)"
    target="$LAYER/$folder_name/$rel"
    init_json="$(python3 -c 'import json,sys; print(json.dumps({"target":sys.argv[1],"size":int(sys.argv[2]),"sha256":sys.argv[3]}))' "$target" "$size" "$sha")"
    c="$(api_post /api/upload/init "$init_json" "$WORK/init.json")"
    if [ "$c" != "200" ]; then
      echo "ERROR: upload/init $target -> http $c: $(cat "$WORK/init.json")" >&2
      exit 1
    fi
    uid="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["upload_id"])' "$WORK/init.json")"
    cs="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("chunk_size", 8388608))' "$WORK/init.json")"
    if [ "$size" -gt 0 ]; then
      local idx=0 off=0
      while [ "$off" -lt "$size" ]; do
        dd if="$f" of="$WORK/chunk.bin" bs=1M iflag=skip_bytes,count_bytes skip="$off" count="$cs" status=none
        local cc
        cc="$(curl -sS "${AUTH[@]}" -X POST --data-binary @"$WORK/chunk.bin" "$VR_URL/api/upload/chunk?id=$uid&index=$idx" -o "$WORK/chunk.json" -w "%{http_code}")"
        if [ "$cc" != "200" ]; then
          echo "ERROR: upload/chunk $target #$idx -> http $cc: $(cat "$WORK/chunk.json")" >&2
          exit 1
        fi
        idx=$((idx + 1))
        off=$((off + cs))
      done
    fi
    local fc
    fc="$(api_post /api/upload/complete "{\"upload_id\":\"$uid\"}" "$WORK/complete.json")"
    if [ "$fc" != "200" ]; then
      echo "ERROR: upload/complete $target -> http $fc: $(cat "$WORK/complete.json")" >&2
      exit 1
    fi
  done < <(find "$local_root" -type f -print0 | sort -z)
}

say "Uploading $F1 and $F2 via VersionRelay chunked upload API ..."
upload_tree "$SAMPLE_DIR/$F1" "$F1"
upload_tree "$SAMPLE_DIR/$F2" "$F2"

say "Sealing layer: $LAYER"
SEAL_REQ="$(python3 -c 'import json,sys; print(json.dumps({"path":sys.argv[1]}))' "$LAYER")"
c="$(api_post /api/seal "$SEAL_REQ" "$OUT_DIR/seal-start.json")"
if [ "$c" = "202" ]; then
  SID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["task_id"])' "$OUT_DIR/seal-start.json")"
  SST=""
  for _ in $(seq 1 300); do
    api_post /api/seal/status "{\"task_id\":\"$SID\"}" "$OUT_DIR/seal-status.json" >/dev/null
    SST="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("state",""))' "$OUT_DIR/seal-status.json")"
    if [ "$SST" = "done" ] || [ "$SST" = "failed" ] || [ "$SST" = "error" ]; then break; fi
    sleep 1
  done
  [ "$SST" = "done" ] || { echo "ERROR: seal ended in state=$SST"; cat "$OUT_DIR/seal-status.json"; exit 1; }
elif [ "$c" != "200" ]; then
  echo "ERROR: seal -> http $c: $(cat "$OUT_DIR/seal-start.json")" >&2
  exit 1
fi
say "Seal completed."

say "Precheck: POST /api/jfrog/plan"
c="$(api_post /api/jfrog/plan "$SEAL_REQ" "$OUT_DIR/plan.json")"
if [ "$c" != "200" ]; then
  echo "ERROR: plan -> http $c: $(cat "$OUT_DIR/plan.json")" >&2
  exit 1
fi
# Assert G2: plan response must not leak server data_dir or root paths.
if grep -Fq "$VR_DATA" "$OUT_DIR/plan.json" || grep -Fq "$VR_ROOT" "$OUT_DIR/plan.json"; then
  echo "ERROR: G2 violation — plan.json leaked server absolute path!" >&2
  exit 1
fi
DIGEST="$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert all(f["precheck"]=="empty" for f in d["folders"]), d; print(d["plan_digest"])' "$OUT_DIR/plan.json")"
say "Precheck passed (all folders empty), plan_digest=${DIGEST:0:12}..."

say "Upload to Artifactory: POST /api/jfrog/upload"
UP_START=$(date +%s)
UP_REQ="$(python3 -c 'import json,sys; print(json.dumps({"path":sys.argv[1],"plan_digest":sys.argv[2]}))' "$LAYER" "$DIGEST")"
c="$(api_post /api/jfrog/upload "$UP_REQ" "$OUT_DIR/upload-start.json")"
if [ "$c" != "200" ] && [ "$c" != "202" ]; then
  echo "ERROR: jfrog/upload -> http $c: $(cat "$OUT_DIR/upload-start.json")" >&2
  exit 1
fi
TID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["task_id"])' "$OUT_DIR/upload-start.json")"
if [ -n "${GB_STOP_CHECK:-}" ]; then
  sleep 3
  STOP_T0=$(date +%s)
  api_post /api/jfrog/stop "{\"task_id\":\"$TID\"}" "$OUT_DIR/stop.json" >/dev/null
  SST2=""
  for _ in $(seq 1 30); do
    api_post /api/jfrog/status "{\"task_id\":\"$TID\"}" "$OUT_DIR/upload-status.json" >/dev/null
    SST2="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("state",""))' "$OUT_DIR/upload-status.json")"
    case "$SST2" in stopped|interrupted|failed|partial|done) break;; esac
    sleep 1
  done
  STOP_ELAPSED=$(( $(date +%s) - STOP_T0 ))
  # No partial artifact: big file must be absent or checksum-mismatched remotely.
  BIG_REMOTE="$LAYER/$F1/big-sample.bin"
  BIG_CODE="$(curl -s -o "$OUT_DIR/big-storage.json" -w '%{http_code}' -u "$UPLOADER_USER:$UPLOADER_PASS" "$ARTIFACTORY_URL/artifactory/api/storage/$REPO_KEY/$BIG_REMOTE")"
  echo "stop_state=$SST2 stop_elapsed=${STOP_ELAPSED}s big_remote_http=$BIG_CODE" | tee "$OUT_DIR/stop-check.txt"
  if [ "$SST2" = "done" ]; then echo "STOP FAIL: upload completed despite stop"; exit 1; fi
  if [ "$STOP_ELAPSED" -gt 5 ]; then echo "STOP FAIL: ${STOP_ELAPSED}s > 5s"; exit 1; fi
  if [ "$BIG_CODE" = "200" ]; then
    python3 - "$OUT_DIR/big-storage.json" "$SAMPLE_DIR/$F1/big-sample.bin" <<'PYEOF' || { echo "STOP FAIL: partial artifact looks complete"; exit 1; }
import json,sys,hashlib
d=json.load(open(sys.argv[1])); local=hashlib.sha256(open(sys.argv[2],'rb').read()).hexdigest()
remote=(d.get("checksums") or {}).get("sha256","")
print("remote sha256 match:", remote==local)
sys.exit(1 if remote==local else 0)
PYEOF
  fi
  echo "STOP CHECK PASS"
  exit 0
fi
UST=""
for _ in $(seq 1 600); do
  api_post /api/jfrog/status "{\"task_id\":\"$TID\"}" "$OUT_DIR/upload-status.json" >/dev/null
  UST="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1])).get("state",""))' "$OUT_DIR/upload-status.json")"
  if [ "$UST" = "done" ] || [ "$UST" = "partial" ] || [ "$UST" = "failed" ] || [ "$UST" = "interrupted" ]; then break; fi
  sleep 2
done
[ "$UST" = "done" ] || { echo "ERROR: upload task ended in state=$UST"; cat "$OUT_DIR/upload-status.json"; exit 1; }
UP_END=$(date +%s)
echo $((UP_END-UP_START)) > "$OUT_DIR/upload-seconds.txt"
say "JFrog upload seconds: $((UP_END-UP_START))"
say "Upload + post-upload verification passed (state=done)."

say "Verify layer latest summary: POST /api/jfrog/latest"
api_post /api/jfrog/latest "$SEAL_REQ" "$OUT_DIR/latest.json" >/dev/null
python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d.get("layer_summary_key")=="all_uploaded", d' "$OUT_DIR/latest.json"

say "Recheck both folders: POST /api/jfrog/recheck"
for FOLDER in "$F1" "$F2"; do
  RC_REQ="$(python3 -c 'import json,sys; print(json.dumps({"path":sys.argv[1],"folder":sys.argv[2]}))' "$LAYER" "$FOLDER")"
  c="$(api_post /api/jfrog/recheck "$RC_REQ" "$OUT_DIR/recheck-${FOLDER}.json")"
  if [ "$c" != "200" ]; then
    echo "ERROR: recheck $FOLDER -> http $c: $(cat "$OUT_DIR/recheck-${FOLDER}.json")" >&2
    exit 1
  fi
  python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); assert d.get("recheck",{}).get("passed") is True, d' "$OUT_DIR/recheck-${FOLDER}.json"
  say "Recheck PASSED: $FOLDER"
done

say "Overwrite double-lock: direct PUT of different content to an existing path must be rejected"
# batch-4 condition 3: behaviour-level proof that the Deploy account
# cannot overwrite. Pick an already-uploaded file, PUT different bytes with
# the uploader credentials, expect rejection and unchanged remote content.
EXISTING_PATH="$(python3 - "$OUT_DIR/upload-status.json" <<'PYEOF'
import json, sys
d = json.load(open(sys.argv[1]))
f = d["folders"][0]
entry = next(e for e in d["files"] if e.get("sub") == f["name"])
rel = entry["rel"]
prefix = f["name"] + "/"
if rel.startswith(prefix):
    rel = rel[len(prefix):]
print(f["target_prefix"].strip("/") + "/" + rel)
PYEOF
)"
if [ -z "$EXISTING_PATH" ]; then
  echo "ERROR: could not determine an existing remote path from upload-status.json" >&2
  exit 1
fi
EXISTING_PATH="${EXISTING_PATH#$REPO_KEY/}"
say "Existing remote path: $EXISTING_PATH"
BEFORE_SHA="$(curl -s -u "$UPLOADER_USER:$UPLOADER_PASS" "$ARTIFACTORY_URL/artifactory/$REPO_KEY/$EXISTING_PATH" | sha256sum | awk '{print $1}')"
PUT_CODE="$(printf 'tampered-content' | curl -s -o "$OUT_DIR/overwrite-put.json" -w '%{http_code}' -u "$UPLOADER_USER:$UPLOADER_PASS" -T - "$ARTIFACTORY_URL/artifactory/$REPO_KEY/$EXISTING_PATH")"
case "$PUT_CODE" in
  4*) say "Overwrite PUT rejected with HTTP $PUT_CODE (expected)" ;;
  *) echo "ERROR: overwrite PUT returned HTTP $PUT_CODE, expected 4xx rejection" >&2; cat "$OUT_DIR/overwrite-put.json" >&2; exit 1 ;;
esac
AFTER_SHA="$(curl -s -u "$UPLOADER_USER:$UPLOADER_PASS" "$ARTIFACTORY_URL/artifactory/$REPO_KEY/$EXISTING_PATH" | sha256sum | awk '{print $1}')"
[ "$BEFORE_SHA" = "$AFTER_SHA" ] || { echo "ERROR: remote content changed after rejected overwrite" >&2; exit 1; }
say "Overwrite double-lock PASSED: remote sha256 unchanged ($BEFORE_SHA)"

# Not in the speed and proxy scenarios (they set GB_LAYER_SUFFIX).
if [ -z "${GB_LAYER_SUFFIX:-}" ]; then
  say "Publish three versions together, then delete and restore on the relay"
  E2E_UPLOADER_PASS="$UPLOADER_PASS" E2E_CSRF="$CSRF" \
    E2E_COOKIE="$(awk '!/^#[^H]/ && NF>=7 {printf "%s%s=%s", s, $6, $7; s="; "}' "$CJ")" \
    python3 "$REPO_ROOT/scripts/e2e/publish_and_delete.py" --relay "$VR_URL" --artifactory "$ARTIFACTORY_URL" \
    --repo "$REPO_KEY" --user "$UPLOADER_USER" --out "$OUT_DIR/remote-files.json" | tee "$OUT_DIR/publish-and-delete.txt"
fi

cat > "$OUT_DIR/run-record.md" <<EOF
# VersionRelay N9-01 Real-Artifactory E2E Run Record

- **UTC Time**: $(date -u +%Y-%m-%dT%H:%M:%SZ)
- **Git Commit**: $(git rev-parse --short HEAD 2>/dev/null || echo unknown)
- **Binary**: ${VR_VER}
- **JFrog CLI**: ${JFROG_VER}
- **Artifactory OSS Image**: ${ARTIFACTORY_IMAGE}
- **Sample Source**: ${SAMPLE_SOURCE}
- **Layer**: ${LAYER} (${F1}, ${F2})

## Results

| Step | Verdict | Evidence |
|---|---|---|
| Artifactory OSS init & permission check (Deploy/Read only, no delete/overwrite) | PASS | permission-check.json |
| VersionRelay jfrog-ping | PASS | jfrog-ping.txt |
| Chunked upload (${F1}, ${F2}) | PASS | version-relay.log |
| Seal | PASS | seal-status.json / seal-start.json |
| Remote Precheck (/api/jfrog/plan, G2 path check) | PASS | plan.json |
| JFrog Upload & Verification | PASS | upload-status.json, latest.json |
| Read-only Recheck (${F1}, ${F2}) | PASS | recheck-${F1}.json, recheck-${F2}.json |
| Overwrite double-lock (direct PUT different content rejected, remote unchanged) | PASS | overwrite-put.json |
$([ -f "$OUT_DIR/remote-files.json" ] && echo "| Three versions together, 409 while publishing, delete/restore leaves Artifactory unchanged | PASS | publish-and-delete.txt, remote-files.json |")
EOF


# Optional/nightly FB-10 visual self-diff hook (N9-17):
if [ -n "${VISUAL_BASELINE_DIR:-}" ] && [ -n "${VISUAL_CURRENT_DIR:-}" ] && [ -f "$REPO_ROOT/tools/walk/visual-self-diff.py" ]; then
  say "Running N9-17 / FB-10 visual self-diff ..."
  MASK_ARG=()
  if [ -n "${VISUAL_MASKS_JSON:-}" ] && [ -f "${VISUAL_MASKS_JSON}" ]; then
    MASK_ARG=(--masks "${VISUAL_MASKS_JSON}")
  fi
  python3 "$REPO_ROOT/tools/walk/visual-self-diff.py" \
    --baseline "$VISUAL_BASELINE_DIR" \
    --current "$VISUAL_CURRENT_DIR" \
    "${MASK_ARG[@]}" \
    --out-md "$OUT_DIR/visual-self-diff.md" \
    --out-json "$OUT_DIR/visual-self-diff.json"
  say "Visual self-diff archived: $OUT_DIR/visual-self-diff.md"
fi

# Optional N9-17 / FB-10 visual self-diff hook (enabled in e2e-nightly when screenshot dirs are provided)
if [ -n "${FB10_BASELINE_DIR:-}" ] && [ -n "${FB10_CURRENT_DIR:-}" ] && [ -f "$REPO_ROOT/tools/walk/visual-self-diff.py" ]; then
  say "Running N9-17 / FB-10 visual self-diff..."
  python3 "$REPO_ROOT/tools/walk/visual-self-diff.py" \
    --baseline "$FB10_BASELINE_DIR" \
    --current "$FB10_CURRENT_DIR" \
    --out-md "$OUT_DIR/fb10-self-diff.md" \
    --out-json "$OUT_DIR/fb10-self-diff.json"
  say "FB-10 visual self-diff archived in $OUT_DIR/fb10-self-diff.md"
fi

say "=== E2E FULL CHAIN PASSED! Archived record in $OUT_DIR/run-record.md ==="
