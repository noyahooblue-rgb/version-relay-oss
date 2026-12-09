#!/usr/bin/env bash
# bench_decoder.sh — 备用脚本 JSON 解码性能基准（M4 增量确认
# 顺手项）：纯 bash 逐字节解码器（json_unescape）面对大列表时的耗时。
#
# 两段测量：
#   A) 解码通路：构造 1500 条目的 Artifactory 深度列表 JSON（Go 风格
#      全转义，中文名以 \uXXXX 形态出现——解码器最坏情况），用脚本里
#      的原函数按 remote_snapshot 的同一套切块/取串/解码逻辑跑一遍，
#      计时并核对条目数。
#   B) 端到端：起桩、备 1500 个文件的版本文件夹（本地与远端一致），
#      计时脚本全一致跑通（本地哈希校验 + 快照解码 + 分类）的总耗时。
#
# 本脚本只测量、不做通过/失败断言（B 段退出码会打印出来供核对）。
# 运行：bash scripts/tests/bench_decoder.sh

set -u

TESTS_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
SCRIPT_UNDER_TEST=$(cd -- "$TESTS_DIR/.." && pwd)/upload_version.sh
WORK=$(mktemp -d)
trap 'rm -rf -- "$WORK"' EXIT

N=${BENCH_N:-1500}

# ---------- A) 解码通路 ----------
BODY="$WORK/list.json"
python3 - "$N" "$BODY" <<'PYEOF'
import hashlib, json, sys
n, path = int(sys.argv[1]), sys.argv[2]
templates = [
    "子目录%d/文件 %d (正式版).bin",
    "模块&组件 %d.dat",
    "it's ok %d.txt",
    "x<y> %d.log",
    "plain-%d.bin",
]
files = []
for i in range(n):
    t = templates[i % len(templates)]
    name = t % ((i % 10, i) if t.count("%d") == 2 else (i,))
    files.append({
        "uri": "/" + name,
        "size": 16,
        "lastModified": "2026-01-01T00:00:00.000Z",
        "folder": False,
        "sha1": hashlib.sha1(name.encode()).hexdigest(),
        "sha256": hashlib.sha256(name.encode()).hexdigest(),
    })
payload = {"uri": "http://stub/artifactory/api/storage/example-repo/V1.2.0A",
           "created": "2026-01-01T00:00:00.000Z", "files": files}
raw = json.dumps(payload, ensure_ascii=True).encode()
raw = raw.replace(b"&", b"\\u0026").replace(b"<", b"\\u003c").replace(b">", b"\\u003e")
with open(path, "wb") as fh:
    fh.write(raw)
PYEOF
BYTES=$(stat -c %s "$BODY")
printf 'A) 列表 JSON：%d 条目，%d 字节（Go 风格全转义）\n' "$N" "$BYTES"

# 抽出脚本里的解码相关函数（JSON_VAL_RE / json_str_raw / utf8_emit /
# json_unescape），与被测对象同一份代码。
awk '/^JSON_VAL_RE=/{f=1} /^json_string\(\)/{f=0} f' "$SCRIPT_UNDER_TEST" > "$WORK/decoder.sh"
# shellcheck disable=SC1091
source "$WORK/decoder.sh"

OUT_TSV="$WORK/decoded.tsv"
: > "$OUT_TSV"
start=$(date +%s%N)
sed 's/"uri"/\n"uri"/g' "$BODY" | while IFS= read -r chunk || [ -n "$chunk" ]; do
    case "$chunk" in
        '"uri"'*) : ;;
        *) continue ;;
    esac
    case "$chunk" in
        *'"folder"'*:[[:space:]]*true*) continue ;;
    esac
    uri=$(json_unescape "$(json_str_raw "$chunk" uri)") || exit 1
    [ -n "$uri" ] || continue
    case "$uri" in
        *'://'*) continue ;;
    esac
    uri=${uri#/}
    [ -n "$uri" ] || continue
    sha=$(printf '%s' "$chunk" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' | head -n 1 | tr 'A-F' 'a-f')
    printf '%s\t%s\n' "$uri" "$sha" >> "$OUT_TSV"
done
end=$(date +%s%N)
DECODED=$(grep -c '' "$OUT_TSV" || true)
printf 'A) 解码+切块解析：%d 条目，耗时 %d.%03d 秒\n' \
    "$DECODED" $(( (end-start)/1000000000 )) $(( (end-start)/1000000 % 1000 ))

# ---------- B) 端到端全一致跑通 ----------
STATE="$WORK/state"
LOCAL="$WORK/local"
BATCH=DEMO-BATCH-001
KIND=正式版本
LAYER_LOCAL="$LOCAL/DEMO-演示项目/$BATCH/$KIND"
mkdir -p "$STATE" "$LAYER_LOCAL/V1.2.0A"
python3 - "$N" "$LAYER_LOCAL/V1.2.0A" <<'PYEOF'
import os, sys
n, base = int(sys.argv[1]), sys.argv[2]
templates = ["子目录%d/文件 %d (正式版).bin", "模块&组件 %d.dat",
             "it's ok %d.txt", "x<y> %d.log", "plain-%d.bin"]
for i in range(n):
    t = templates[i % len(templates)]
    name = t % ((i % 10, i) if t.count("%d") == 2 else (i,))
    dest = os.path.join(base, name)
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    with open(dest, "wb") as fh:
        fh.write(b"bench-payload\n")
PYEOF
(cd "$LAYER_LOCAL" && find . -type f -printf '%P\n' | LC_ALL=C sort \
    | while IFS= read -r f; do sha256sum -- "$f"; done) > "$STATE/manifest.txt"
cat > "$STATE/relay_targets.json" <<EOF
{"path":"DEMO-演示项目/$BATCH/$KIND","state":"sealed","template":"example-repo/","base_prefix":"example-repo/","folders":[{"name":"V1.2.0A","target_prefix":"example-repo/V1.2.0A/","file_count":$N}],"legacy_sealed":[]}
EOF
mkdir -p "$STATE/remote/example-repo"
cp -r -- "$LAYER_LOCAL/V1.2.0A" "$STATE/remote/example-repo/V1.2.0A"

free_port() {
    python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}
RPORT=$(free_port)
APORT=$(free_port)
STUB_STATE_DIR=$STATE python3 "$TESTS_DIR/stub_server.py" relay "$RPORT" &
RPID=$!
STUB_STATE_DIR=$STATE python3 "$TESTS_DIR/stub_server.py" artifactory "$APORT" &
APID=$!
trap 'kill "$RPID" "$APID" 2>/dev/null; rm -rf -- "$WORK"' EXIT
sleep 1

start=$(date +%s%N)
OUT=$(RELAY_BASE="http://127.0.0.1:$RPORT" \
    JFROG_URL="http://127.0.0.1:$APORT/artifactory" \
    JFROG_REPO_NAME=example-repo \
    REMOTE_ROOT=DEMO-演示项目 \
    LOCAL_BASE_DIR="$LOCAL" \
    JFROG_USER=stub-user JFROG_API_KEY=stub-key \
    UPLOAD_VERSION_CONF="$WORK/no-such.conf" \
    bash "$SCRIPT_UNDER_TEST" --kind "$KIND" "$BATCH" 2>&1)
RC=$?
end=$(date +%s%N)
PUTS=0
if [ -f "$STATE/requests-artifactory.log" ]; then
    PUTS=$(grep -c '^PUT ' "$STATE/requests-artifactory.log" || true)
fi
printf 'B) 端到端全一致跑通：%d 个文件，退出码 %d，PUT %s 次，总耗时 %d.%03d 秒\n' \
    "$N" "$RC" "$PUTS" $(( (end-start)/1000000000 )) $(( (end-start)/1000000 % 1000 ))
case "$OUT" in
    *'全部完成'*) : ;;
    *) printf 'B) 注意：未见「全部完成」输出，尾部输出如下：\n%s\n' "$(printf '%s' "$OUT" | tail -n 5)" ;;
esac
