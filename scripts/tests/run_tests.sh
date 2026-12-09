#!/usr/bin/env bash
# upload_version.sh（0.8.0 M4 备份脚本）harness —— 本地桩测试。
#
# 用 scripts/tests/stub_server.py 起两个桩：VersionRelay 只读端点
# （targets/manifest）与 Artifactory 存储面（PUT / storage list /
# storage info），状态全部落在临时目录的文件里，绝不连真实
# Artifactory（真实联调是 M8 的事）。
#
# 运行：bash scripts/tests/run_tests.sh
# 退出码 0 = 全部用例通过。

set -u

TESTS_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
SCRIPT_UNDER_TEST=$(cd -- "$TESTS_DIR/.." && pwd)/upload_version.sh
WORK=$(mktemp -d)
STATE="$WORK/state"
LOCAL="$WORK/local"
BATCH=DEMO-BATCH-001
KIND=正式版本

free_port() {
    python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}
RPORT=$(free_port)
APORT=$(free_port)

STUB_STATE_DIR=$STATE python3 "$TESTS_DIR/stub_server.py" relay "$RPORT" &
RPID=$!
STUB_STATE_DIR=$STATE python3 "$TESTS_DIR/stub_server.py" artifactory "$APORT" &
APID=$!
cleanup() {
    kill "$RPID" "$APID" 2>/dev/null
    rm -rf -- "$WORK"
}
trap cleanup EXIT

wait_port() {
    python3 - "$1" <<'PYEOF'
import socket, sys, time
port = int(sys.argv[1])
for _ in range(100):
    try:
        socket.create_connection(("127.0.0.1", port), 0.2).close()
        sys.exit(0)
    except OSError:
        time.sleep(0.1)
sys.exit(1)
PYEOF
}
wait_port "$RPORT" || { echo "relay 桩未就绪"; exit 1; }
wait_port "$APORT" || { echo "artifactory 桩未就绪"; exit 1; }

export RELAY_BASE="http://127.0.0.1:$RPORT"
export JFROG_URL="http://127.0.0.1:$APORT/artifactory"
export JFROG_REPO_NAME=example-repo
export REMOTE_ROOT=DEMO-演示项目
export LOCAL_BASE_DIR=$LOCAL
export JFROG_USER=stub-user
export JFROG_API_KEY=stub-key
export UPLOAD_VERSION_CONF="$WORK/no-such.conf"

LAYER_LOCAL="$LOCAL/$REMOTE_ROOT/$BATCH/$KIND"

build_fixtures() {
    rm -rf -- "$STATE" "$LOCAL"
    mkdir -p "$STATE" "$LAYER_LOCAL/V1.2.0A/子目录" "$LAYER_LOCAL/V1.2.0B"
    printf 'app-binary-v1\n' > "$LAYER_LOCAL/V1.2.0A/app.bin"
    printf '子目录说明\n' > "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
    printf 'data-file-b\n' > "$LAYER_LOCAL/V1.2.0B/数据.dat"
    printf 'root-loose\n' > "$LAYER_LOCAL/层根.txt"
    (cd "$LAYER_LOCAL" && find . -type f -printf '%P\n' | LC_ALL=C sort \
        | while IFS= read -r f; do sha256sum -- "$f"; done) > "$STATE/manifest.txt"
    cat > "$STATE/relay_targets.json" <<EOF
{"path":"DEMO-演示项目/$BATCH/$KIND","state":"sealed","template":"example-repo/","base_prefix":"example-repo/","folders":[{"name":"V1.2.0A","target_prefix":"example-repo/V1.2.0A/","file_count":2},{"name":"V1.2.0B","target_prefix":"example-repo/V1.2.0B/","file_count":1},{"name":"V1.2.0E","target_prefix":"example-repo/V1.2.0E/","file_count":0}],"legacy_sealed":[]}
EOF
}

set_layer_state() {
    sed -i "s/\"state\":\"[a-z]*\"/\"state\":\"$1\"/" "$STATE/relay_targets.json"
}

# 特殊文件名夹具（M4 复核 M4-1/M4-2）：版本文件夹名带 &（服务端
# JSON 会把它转义成 &），文件名覆盖中文、空格、圆括号、&、+、'、<、>
# 八类字符。桩可用 escape_json 控制把两类 JSON 都按 Go 风格转义返回。
SPECIAL_FOLDER='V1.2.0&C'
build_special_fixtures() {
    rm -rf -- "$STATE" "$LOCAL"
    mkdir -p "$STATE" "$LAYER_LOCAL/$SPECIAL_FOLDER"
    printf 'special-1\n' > "$LAYER_LOCAL/$SPECIAL_FOLDER/说明 (1).txt"
    printf 'special-2\n' > "$LAYER_LOCAL/$SPECIAL_FOLDER/a&b+c.txt"
    printf 'special-3\n' > "$LAYER_LOCAL/$SPECIAL_FOLDER/it's ok.txt"
    printf 'special-4\n' > "$LAYER_LOCAL/$SPECIAL_FOLDER/x<y>.txt"
    (cd "$LAYER_LOCAL" && find . -type f -printf '%P\n' | LC_ALL=C sort \
        | while IFS= read -r f; do sha256sum -- "$f"; done) > "$STATE/manifest.txt"
    cat > "$STATE/relay_targets.json" <<EOF
{"path":"DEMO-演示项目/$BATCH/$KIND","state":"sealed","template":"example-repo/","base_prefix":"example-repo/","folders":[{"name":"$SPECIAL_FOLDER","target_prefix":"example-repo/$SPECIAL_FOLDER/","file_count":4}],"legacy_sealed":[]}
EOF
}

begin_special() {
    CURCASE=$1
    build_special_fixtures
    printf '\n== %s\n' "$CURCASE"
}

# 0 字节文件夹具（0.8.2）：标准三文件层 + V1.2.0A 内一个
# 0 字节文件「空.txt」。清单由文件本身算出（含空文件的标准空值
# 校验和），与真实 CLI 1.39.7 对 0 字节件的回答形状一致（列表与
# 信息接口都不返回 size 字段，见 omit_size 控制）。
build_zero_fixtures() {
    rm -rf -- "$STATE" "$LOCAL"
    mkdir -p "$STATE" "$LAYER_LOCAL/V1.2.0A/子目录" "$LAYER_LOCAL/V1.2.0B"
    printf 'app-binary-v1\n' > "$LAYER_LOCAL/V1.2.0A/app.bin"
    : > "$LAYER_LOCAL/V1.2.0A/空.txt"
    printf '子目录说明\n' > "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
    printf 'data-file-b\n' > "$LAYER_LOCAL/V1.2.0B/数据.dat"
    printf 'root-loose\n' > "$LAYER_LOCAL/层根.txt"
    (cd "$LAYER_LOCAL" && find . -type f -printf '%P\n' | LC_ALL=C sort \
        | while IFS= read -r f; do sha256sum -- "$f"; done) > "$STATE/manifest.txt"
    cat > "$STATE/relay_targets.json" <<EOF
{"path":"DEMO-演示项目/$BATCH/$KIND","state":"sealed","template":"example-repo/","base_prefix":"example-repo/","folders":[{"name":"V1.2.0A","target_prefix":"example-repo/V1.2.0A/","file_count":3},{"name":"V1.2.0B","target_prefix":"example-repo/V1.2.0B/","file_count":1},{"name":"V1.2.0E","target_prefix":"example-repo/V1.2.0E/","file_count":0}],"legacy_sealed":[]}
EOF
}

begin_zero() {
    CURCASE=$1
    build_zero_fixtures
    printf '\n== %s\n' "$CURCASE"
}

seed_zero_all() {
    seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
    seed_remote "example-repo/V1.2.0A/空.txt" "$LAYER_LOCAL/V1.2.0A/空.txt"
    seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
    seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
}

seed_special_all() {
    seed_remote "example-repo/$SPECIAL_FOLDER/说明 (1).txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/说明 (1).txt"
    seed_remote "example-repo/$SPECIAL_FOLDER/a&b+c.txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/a&b+c.txt"
    seed_remote "example-repo/$SPECIAL_FOLDER/it's ok.txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/it's ok.txt"
    seed_remote "example-repo/$SPECIAL_FOLDER/x<y>.txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/x<y>.txt"
}

expected_put_line() { # <仓库相对路径> → 桩日志里应出现的 PUT 原始行
    python3 -c 'import sys, urllib.parse; print("PUT /artifactory/" + urllib.parse.quote(sys.argv[1]))' "$1"
}

expect_put_path() { # <仓库相对路径>：断言桩收到的 PUT 路径逐字节为期望编码
    local want
    want=$(expected_put_line "$1")
    if grep -qxF "$want" "$STATE/requests-artifactory.log"; then
        pass "PUT 路径逐字节一致: $1"
    else
        fail "PUT 路径与期望编码不符: 期望「$want」"
    fi
}

seed_remote() { # <仓库相对路径> <源文件>
    local dest="$STATE/remote/$1"
    mkdir -p -- "$(dirname -- "$dest")"
    cp -- "$2" "$dest"
}

PASSN=0
FAILN=0
CURCASE=''
begin_case() {
    CURCASE=$1
    build_fixtures
    printf '\n== %s\n' "$CURCASE"
}
pass() { PASSN=$((PASSN+1)); printf '  ok - %s\n' "$1"; }
fail() { FAILN=$((FAILN+1)); printf '  NG - %s\n' "$1"; }
expect_rc() {
    if [ "$RC" -eq "$1" ]; then pass "退出码 $1"; else fail "期望退出码 $1，实际 $RC"; fi
}
expect_out() {
    case "$OUT" in
        *"$1"*) pass "输出含「$1」" ;;
        *) fail "输出缺少「$1」" ;;
    esac
}
put_count() {
    if [ -f "$STATE/requests-artifactory.log" ]; then
        grep -c '^PUT ' "$STATE/requests-artifactory.log" || true
    else
        printf '0'
    fi
}
expect_puts() {
    local n
    n=$(put_count)
    if [ "$n" = "$1" ]; then pass "PUT 次数 $1"; else fail "期望 PUT $1 次，实际 $n 次"; fi
}
info_get_count() {
    if [ -f "$STATE/requests-artifactory.log" ]; then
        grep '^GET ' "$STATE/requests-artifactory.log" | grep 'api/storage' | grep -vc 'list&deep=1' || true
    else
        printf '0'
    fi
}
expect_no_info_gets() {
    local n
    n=$(info_get_count)
    if [ "$n" = "0" ]; then pass '未发出逐文件信息查询'; else fail "发出了 $n 次逐文件信息查询（不应逐文件查）"; fi
}

VR_ENV=()
run_vr() {
    OUT=$(env "${VR_ENV[@]}" bash "$SCRIPT_UNDER_TEST" "$@" 2>&1)
    RC=$?
    VR_ENV=()
}

# ---------- 参数类 ----------
begin_case '--kind 缺失 → 退出 1'
run_vr "$BATCH"
expect_rc 1
expect_out '--kind 必填'

begin_case '--overwrite → 退出 1（语义已取消）'
run_vr --kind "$KIND" --overwrite "$BATCH"
expect_rc 1
expect_out '--overwrite 已取消'

begin_case '两个位置参数 → 退出 1'
run_vr --kind "$KIND" "$BATCH" EXTRA
expect_rc 1

# ---------- 目标同源（退出 8） ----------
begin_case '目标展开接口不可达 → 退出 8 且零 PUT'
VR_ENV=(RELAY_BASE=http://127.0.0.1:1)
run_vr --kind "$KIND" "$BATCH"
expect_rc 8
expect_puts 0

begin_case '本地模板与服务端目标不一致 → 退出 8 且零 PUT'
VR_ENV=(JFROG_REPO_NAME=other-repo)
run_vr --kind "$KIND" "$BATCH"
expect_rc 8
expect_out '目标不一致'
expect_puts 0

# ---------- 封版状态门（退出 3） ----------
begin_case '未封版 → 退出 3'
set_layer_state unsealed
run_vr --kind "$KIND" "$BATCH"
expect_rc 3
expect_out '未封版'

begin_case '封版异常 → 退出 3'
set_layer_state abnormal
run_vr --kind "$KIND" "$BATCH"
expect_rc 3
expect_out '封版异常'

begin_case '封版中 → 退出 3'
set_layer_state sealing
run_vr --kind "$KIND" "$BATCH"
expect_rc 3
expect_out '正在封版中'

begin_case '旧格式封版 → 退出 3（防御性拒绝）'
sed -i 's/"legacy_sealed":\[\]/"legacy_sealed":["V1.2.0A"]/' "$STATE/relay_targets.json"
set_layer_state unsealed
run_vr --kind "$KIND" "$BATCH"
expect_rc 3
expect_out '旧格式封版'

# ---------- 本地校验（退出 5） ----------
begin_case '本地缺文件 → 退出 5 且零 PUT'
rm -- "$LAYER_LOCAL/V1.2.0B/数据.dat"
run_vr --kind "$KIND" "$BATCH"
expect_rc 5
expect_out '本地缺文件'
expect_puts 0

begin_case '本地文件与清单哈希不一致 → 退出 5 且零 PUT'
printf 'tampered\n' >> "$LAYER_LOCAL/V1.2.0A/app.bin"
run_vr --kind "$KIND" "$BATCH"
expect_rc 5
expect_out '哈希不一致'
expect_puts 0

# ---------- 首次上传 / 幂等 / 补传 ----------
begin_case '首次上传 → 退出 0，3 个文件 PUT，根散文件不传'
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 3
if [ -f "$STATE/remote/example-repo/V1.2.0A/子目录/说明.txt" ] && [ -f "$STATE/remote/example-repo/V1.2.0B/数据.dat" ]; then
    pass '远端文件落位（含中文名/子目录）'
else
    fail '远端文件未齐'
fi
if [ ! -e "$STATE/remote/example-repo/层根.txt" ]; then
    pass '类型层根散文件未上传'
else
    fail '根散文件被误传'
fi

begin_case '全一致重跑 → 退出 0 且零 PUT（标记已上传）'
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
expect_out '零传输'

begin_case '补传：部分已存在且一致 → 只传缺失'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 2

# ---------- 拦截（退出 7） ----------
begin_case '目标有异物 → 退出 7、列路径与指引、整体零 PUT'
printf 'other-content\n' > "$WORK/other.bin"
seed_remote "example-repo/V1.2.0A/app.bin" "$WORK/other.bin"
seed_remote "example-repo/V1.2.0B/多余.bin" "$WORK/other.bin"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_out '请联系 JFrog 版本管理员手动删除以下路径后重试'
expect_out 'example-repo/V1.2.0A/app.bin'
expect_out 'example-repo/V1.2.0B/多余.bin'
expect_puts 0

begin_case '远端 sha256 为空但三项一致 → 按甲判一致不拦截（退出 0，只补传其余）'
# 口径变更（0.8.1）：旧口径「sha256 为空判不一致」已被
# 三项比对取代——sha256 取不到时大小/SHA-1/MD5 全等即一致。本用例
# 取代原「远端 sha256 为空 → 按不一致拦截退出 7」。
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 2

begin_case '远端 sha256 为空且 sha1 不一致 → 按不一致拦截退出 7'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/bad_sha1"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case '列表以 sha2 字段给出哈希 → 视同 sha256 判一致（退出 0、零 PUT）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/sha2_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0

begin_case '列表缺 sha256/sha2 但三项齐全 → 按甲判一致且不逐文件查询'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
info_gets=$(grep '^GET ' "$STATE/requests-artifactory.log" | grep 'api/storage' | grep -vc 'list&deep=1' || true)
if [ "$info_gets" = "0" ]; then
    pass '未发出逐文件信息查询'
else
    fail "发出了 $info_gets 次逐文件信息查询（三项齐全时不应退回逐文件查）"
fi

begin_case 'ZB-3 列表缺 size（sha1/md5 齐全、无 sha256）→ 退回逐文件查询补 size 后按甲判一致（退出 0、零 PUT）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/omit_size_list"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
if [ "$(info_get_count)" -ge 1 ]; then pass '列表缺 size 时已退回逐文件信息查询补 size'; else fail '列表缺 size 时未退回逐文件信息查询'; fi

begin_case '列表字段稀疏（只有 uri/size）→ 退回逐文件查询后判一致（退出 0、零 PUT）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/sparse_list"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
info_gets=$(grep '^GET ' "$STATE/requests-artifactory.log" | grep 'api/storage' | grep -vc 'list&deep=1' || true)
if [ "$info_gets" -ge 1 ]; then
    pass '已退回逐文件信息查询'
else
    fail '字段稀疏时未退回逐文件信息查询'
fi

# ---------- Q1 补证（0.8.1 增量确认 Q1，逐条对 口径） ----------
begin_case 'Q1-1 列表 sha2 哈希与本地不一致 → 按 sha256 口径 PUT 前拦截退出 7、零 PUT'
printf 'other-content\n' > "$WORK/other.bin"
seed_remote "example-repo/V1.2.0A/app.bin" "$WORK/other.bin"
: > "$STATE/sha2_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case 'Q1-2 列表无 sha256、仅 md5 不一致 → 按甲判不一致退出 7（同平台 TestTripleCompareOnlyMD5Differs 结论）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/bad_md5"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case 'Q1-2 列表无 sha256、仅大小不一致 → 按甲判不一致退出 7（同平台 TestTripleCompareOnlySizeDiffers 结论）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/bad_size"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case 'Q1-3 sha256 在列表与信息接口都取不到且 sha1 两处都缺失 → 判不一致退出 7，绝不作一致跳过'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/omit_sha1"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case 'Q1-3 sha256 在列表与信息接口都取不到且 md5 两处都缺失 → 判不一致退出 7，绝不作一致跳过'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/omit_md5"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_case 'Q1-3 sha256 在列表与信息接口都取不到且大小两处都缺失 → 判不一致退出 7，绝不作一致跳过'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/omit_size"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

# ---------- 0 字节规则（0.8.2）：与 Go tripleEqual 逐字一致 ----------
# 第 1 组（0 字节判一致）与第 3 组（仅一个校验值为标准空值判不
# 一致）走本夹具；第 2 组（缺 size 的非空文件判不一致）即上一
# 个 Q1-3 用例（app.bin 非空、两处缺 size → 退出 7），不重复。
begin_zero ' 0 字节文件：远端两处缺 size 且两项校验值均为标准空值 → 判一致，退出 0、零 PUT'
seed_zero_all
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/omit_size"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
expect_out '零传输'

begin_zero ' 0 字节文件：远端两处缺 size 且仅 SHA-1 为标准空值（MD5 缺失）→ 判不一致退出 7、零 PUT'
seed_zero_all
: > "$STATE/no_sha256_list"
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/empty_sha"
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/omit_size"
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/omit_md5"
run_vr --kind "$KIND" "$BATCH"
expect_rc 7
expect_puts 0

begin_zero 'B2 列表返回 sha256（空内容标准值 e3b0c442…）且不返回 size → sha256 优先路径判一致，退出 0、零 PUT、零逐文件查询'
# 走查第 1 轮 B2：sha256 在场时 remote_match 只比 sha256，
# 不得再要求 size（列表与信息接口对 0 字节件都不返回 size）。
# 本用例不开 no_sha256_list、不设 empty_sha——列表按桩默认带
# 远端空文件的真实 sha256；仅以 omit_size 去掉 size 字段。
seed_zero_all
printf 'example-repo/V1.2.0A/空.txt\n' > "$STATE/omit_size"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
expect_out '零传输'
expect_no_info_gets

begin_case 'Q1-4 本地文件与清单哈希不一致 → 退出 5 且对 Artifactory 零请求（SHA-256 校验门先于一切远端比对与本地三项计算）'
printf 'tampered\n' >> "$LAYER_LOCAL/V1.2.0A/app.bin"
run_vr --kind "$KIND" "$BATCH"
expect_rc 5
if [ ! -s "$STATE/requests-artifactory.log" ]; then
    pass 'Artifactory 零请求（未进入远端比对）'
else
    fail '本地校验失败时仍发出了 Artifactory 请求'
fi

begin_case 'Q1-5 全一致（列表带 sha256）→ 退出 0、零 PUT、且零逐文件信息查询'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/requests-artifactory.log"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0
expect_no_info_gets

begin_case 'Q1-5 首次上传全程 → 退出 0、3 PUT、且零逐文件信息查询（上传后核对走全量快照）'
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 3
expect_no_info_gets

# ---------- 查询失败 / 核对失败（退出 6） ----------
begin_case '远端列表查询失败 → 退出 6 且零 PUT（不判远端为空）'
: > "$STATE/fail_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_puts 0

begin_case 'PUT 被吞（201 未落盘）→ 上传后核对不通过退出 6'
: > "$STATE/drop_put"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_out '上传后核对不通过'

# ---------- --only ----------
begin_case '--only 只传指定版本文件夹'
run_vr --kind "$KIND" --only V1.2.0B "$BATCH"
expect_rc 0
expect_puts 1
if [ -f "$STATE/remote/example-repo/V1.2.0B/数据.dat" ] && [ ! -e "$STATE/remote/example-repo/V1.2.0A/app.bin" ]; then
    pass '只落位所选夹'
else
    fail '--only 落位不符'
fi

begin_case '--only 未知文件夹 → 退出 1'
run_vr --kind "$KIND" --only V9.9.9 "$BATCH"
expect_rc 1
expect_out '不在清单分组中'

# ---------- R3：方法白名单与单点收敛 ----------
begin_case 'http_req 拒绝 DELETE（源内调用单点）'
( export UPLOAD_VERSION_SOURCE_ONLY=1
  source "$SCRIPT_UNDER_TEST"
  http_req DELETE "http://127.0.0.1:$APORT/artifactory/example-repo/x" ) >"$WORK/del.out" 2>"$WORK/del.err"
DRC=$?
if [ "$DRC" -ne 0 ]; then pass "DELETE 被拒绝（退出 $DRC）"; else fail 'DELETE 未被拒绝'; fi
if grep -q '拒绝方法 DELETE' "$WORK/del.err"; then pass '拒绝文案在位'; else fail '缺少拒绝文案'; fi
if [ -f "$STATE/requests-artifactory.log" ] && grep -q '^DELETE ' "$STATE/requests-artifactory.log"; then
    fail '桩收到了 DELETE 请求'
else
    pass '桩未收到 DELETE'
fi

begin_case 'grep 门禁：客户端调用只出现在 http_req 内且仅一处'
read -r FN_START FN_END < <(awk '
    /^http_req\(\) \{/ {start=NR; depth=0; inf=1}
    inf { n=gsub(/\{/, "{"); m=gsub(/\}/, "}"); depth+=n-m; if (depth==0) {print start, NR; exit} }
' "$SCRIPT_UNDER_TEST")
OUTSIDE=$(grep -in 'curl' "$SCRIPT_UNDER_TEST" | awk -F: -v s="$FN_START" -v e="$FN_END" '$1<s || $1>e')
INSIDE_N=$(sed -n "${FN_START},${FN_END}p" "$SCRIPT_UNDER_TEST" | grep -ci 'curl' || true)
if [ -n "$FN_START" ] && [ -z "$OUTSIDE" ]; then pass 'http_req 外零客户端字样'; else fail "http_req 外出现客户端字样: $OUTSIDE"; fi
if [ "$INSIDE_N" = "1" ]; then pass 'http_req 内恰一处调用'; else fail "http_req 内调用数 $INSIDE_N"; fi

# ---------- M4-1/M4-2：JSON 转义解码 + 路径逐字节编码 ----------
begin_special '特殊文件名首次上传（原样 JSON）→ 退出 0、4 PUT、路径逐字节一致'
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 4
expect_put_path "example-repo/$SPECIAL_FOLDER/说明 (1).txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/a&b+c.txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/it's ok.txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/x<y>.txt"
if [ -f "$STATE/remote/example-repo/$SPECIAL_FOLDER/说明 (1).txt" ] && [ -f "$STATE/remote/example-repo/$SPECIAL_FOLDER/x<y>.txt" ]; then
    pass '远端特殊名文件落位'
else
    fail '远端特殊名文件未齐'
fi

begin_special '特殊文件名补传（原样 JSON）→ 只传缺失 2 个'
seed_remote "example-repo/$SPECIAL_FOLDER/说明 (1).txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/说明 (1).txt"
seed_remote "example-repo/$SPECIAL_FOLDER/a&b+c.txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/a&b+c.txt"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 2

begin_special '特殊文件名全一致（原样 JSON）→ 零 PUT'
seed_special_all
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0

begin_special '特殊文件名首次上传（转义 JSON）→ 退出 0、4 PUT、路径逐字节一致'
: > "$STATE/escape_json"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 4
expect_put_path "example-repo/$SPECIAL_FOLDER/说明 (1).txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/a&b+c.txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/it's ok.txt"
expect_put_path "example-repo/$SPECIAL_FOLDER/x<y>.txt"

begin_special '特殊文件名补传（转义 JSON）→ 只传缺失 2 个'
: > "$STATE/escape_json"
seed_remote "example-repo/$SPECIAL_FOLDER/说明 (1).txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/说明 (1).txt"
seed_remote "example-repo/$SPECIAL_FOLDER/a&b+c.txt" "$LAYER_LOCAL/$SPECIAL_FOLDER/a&b+c.txt"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 2

begin_special '特殊文件名全一致（转义 JSON）→ 零 PUT（不误判缺失/多余）'
: > "$STATE/escape_json"
seed_special_all
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 0

# ---------- M4-3：预检后远端被写入，PUT 403 的处置 ----------
begin_case 'PUT 403 且远端已被植入一致内容 → 按成功计、退出 0'
mkdir -p "$STATE/plant/example-repo/V1.2.0A"
cp -- "$LAYER_LOCAL/V1.2.0A/app.bin" "$STATE/plant/example-repo/V1.2.0A/app.bin"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/put_forbidden"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_out '按成功计'
expect_puts 3

begin_case 'PUT 403 且远端已被植入不一致内容 → 退出 6 并点名（不是 7）'
printf 'other-content\n' > "$WORK/other.bin"
mkdir -p "$STATE/plant/example-repo/V1.2.0A"
cp -- "$WORK/other.bin" "$STATE/plant/example-repo/V1.2.0A/app.bin"
printf 'example-repo/V1.2.0A/app.bin\n' > "$STATE/put_forbidden"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_out 'V1.2.0A/app.bin'
expect_puts 1

# ---------- M4-4：http_req 防透传注入 + 凭据清理 ----------
begin_case 'http_req 拒绝透传参数注入（-X / --request / -K / --config）'
ARTLOG="$STATE/requests-artifactory.log"
artlog_lines() { if [ -f "$ARTLOG" ]; then grep -c '' "$ARTLOG" || true; else printf '0'; fi; }
INJ_BEFORE=$(artlog_lines)
inj_try() {
    ( export UPLOAD_VERSION_SOURCE_ONLY=1
      source "$SCRIPT_UNDER_TEST"
      http_req GET "http://127.0.0.1:$APORT/artifactory/example-repo/x" "$@" ) >"$WORK/inj.out" 2>"$WORK/inj.err"
    local irc=$?
    if [ "$irc" -ne 0 ] && grep -q '拒绝参数' "$WORK/inj.err"; then
        pass "注入被拒: $1"
    else
        fail "注入未被拒: $*（rc=$irc）"
    fi
}
inj_try -X DELETE
inj_try --request DELETE
inj_try --request=DELETE
inj_try -K /tmp/evil.cfg
inj_try --config /tmp/evil.cfg
inj_try --config=/tmp/evil.cfg
if [ "$(artlog_lines)" = "$INJ_BEFORE" ]; then pass '桩未收到任何注入请求'; else fail '桩收到了注入请求'; fi

begin_case '凭据/工作目录清理：退出 3 后与 TERM 中断后 TMPDIR 无残留'
mkdir -p "$WORK/tmp"
set_layer_state unsealed
VR_ENV=(TMPDIR="$WORK/tmp")
run_vr --kind "$KIND" "$BATCH"
expect_rc 3
left=$(find "$WORK/tmp" -mindepth 1 | grep -c '' || true)
if [ "$left" = "0" ]; then pass '退出 3 后工作目录已清理'; else fail "退出 3 后 TMPDIR 残留 $left 项"; fi
: > "$STATE/hang_targets"
setsid env TMPDIR="$WORK/tmp" bash "$SCRIPT_UNDER_TEST" --kind "$KIND" "$BATCH" >"$WORK/term.out" 2>&1 &
TPID=$!
sleep 2
kill -TERM -$TPID 2>/dev/null || kill -TERM $TPID 2>/dev/null
wait $TPID 2>/dev/null
TRC=$?
rm -f "$STATE/hang_targets"
if [ "$TRC" -ne 0 ]; then pass "TERM 后脚本退出（rc=$TRC）"; else fail 'TERM 后脚本未退出'; fi
left=$(find "$WORK/tmp" -mindepth 1 | grep -c '' || true)
if [ "$left" = "0" ]; then pass 'TERM 后工作目录已清理'; else fail "TERM 后 TMPDIR 残留 $left 项"; fi

# ---------- M4-5：列表响应中途截断 ----------
begin_case '列表响应中途截断 → 退出 6 且零 PUT（不把部分当全量）'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
: > "$STATE/truncate_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_puts 0

# ---------- 收尾轮：转义边界（\/ 正例、控制/未知转义判错） ----------
begin_case 'JSON 字符串 \/ 转义 → 解码为 /、首次上传退出 0'
: > "$STATE/escape_slash"
run_vr --kind "$KIND" "$BATCH"
expect_rc 0
expect_puts 3

begin_case '列表 uri 含 \n 控制转义 → 判解析错误、退出 6 且零 PUT'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
printf '%s' '\n' > "$STATE/bad_escape_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_puts 0

begin_case '列表 uri 含 \q 未知转义 → 判解析错误、退出 6 且零 PUT'
seed_remote "example-repo/V1.2.0A/app.bin" "$LAYER_LOCAL/V1.2.0A/app.bin"
seed_remote "example-repo/V1.2.0A/子目录/说明.txt" "$LAYER_LOCAL/V1.2.0A/子目录/说明.txt"
seed_remote "example-repo/V1.2.0B/数据.dat" "$LAYER_LOCAL/V1.2.0B/数据.dat"
printf '%s' '\q' > "$STATE/bad_escape_list"
run_vr --kind "$KIND" "$BATCH"
expect_rc 6
expect_puts 0

begin_case '展开响应文件夹名含 \t 控制转义 → 判解析错误、退出 8 且零 PUT'
cat > "$STATE/relay_targets.json" <<EOF
{"path":"DEMO-演示项目/$BATCH/$KIND","state":"sealed","template":"example-repo/","base_prefix":"example-repo/","folders":[{"name":"V1.2.0BADESC","target_prefix":"example-repo/V1.2.0A/","file_count":2},{"name":"V1.2.0B","target_prefix":"example-repo/V1.2.0B/","file_count":1}],"legacy_sealed":[]}
EOF
printf '%s' '\t' > "$STATE/bad_escape_targets"
run_vr --kind "$KIND" "$BATCH"
expect_rc 8
expect_puts 0

# ---------- --only 边界 ----------
begin_case '--only 空文件夹 → 提示跳过、退出 0、零 PUT'
run_vr --kind "$KIND" --only V1.2.0E "$BATCH"
expect_rc 0
expect_out '空文件夹'
expect_puts 0

begin_case '--only 空文件夹与普通夹混合 → 只传普通夹'
run_vr --kind "$KIND" --only V1.2.0E,V1.2.0B "$BATCH"
expect_rc 0
expect_puts 1

begin_case '--only 未知文件夹 → 退出 1 并列出可选名'
run_vr --kind "$KIND" --only V9.9.9 "$BATCH"
expect_rc 1
expect_out '可选'
expect_out 'V1.2.0A'

printf '\n==== harness 结果: 通过 %d，失败 %d ====\n' "$PASSN" "$FAILN"
[ "$FAILN" -eq 0 ]
