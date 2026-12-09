#!/usr/bin/env bash
# upload_version.sh — VersionRelay（版本中转站）备用上传脚本（脚本版本 0.8.0-m4）
#
# 定位（plan-0.8.0 §8 降级口径）：只做「首次上传」和「补传」——把本地已有的
# 版本文件按类型层封版清单补齐到 JFrog。不做重复发布、不做覆盖、不做远端
# 删除。重复发布请用网页（网页同样不删远端：会拦截并提示需先清理远端，
# 管理员手动删后重新检查再传）。
#
# 流程：
#   1) 向 VersionRelay 的只读目标展开接口（GET /api/jfrog/targets/expand）
#      取该类型层的封版状态、旧格式封版标记与每个版本文件夹的展开目标
#      路径——目标以服务端返回为准（目标同源，B8）：
#        - 接口不可达 → 直接报错退出（退出码 8），绝不回退用本地配置
#          拼目标上传；
#        - 脚本本地模板展开结果与服务端不一致 → 退出码 8、零上传。
#   2) 封版状态门：未封版 / 封版中 / 封版异常 / 旧格式封版（0.7.0 第 4 层
#      封版）一律拒绝（退出码 3，文案分别写明是哪一种，引导先在网页处理）。
#   3) 拉取类型层总清单（GET /api/manifest），以清单为一致性基准校验本地
#      文件：所选版本文件夹内缺文件或哈希不一致 → 报错退出（退出码 5）、
#      不上传；清单外多出的本地文件不上传（本地磁盘内容不得绕过清单）。
#   4) 对全部所选版本文件夹先做远端预检（全量快照比对），全部预检完成
#      才开始传输：任一夹远端非空且与清单不一致（哈希不同、远端哈希为
#      空、或有清单外文件）→ 整体中止（退出码 7），提示「请联系 JFrog
#      版本管理员手动删除以下路径后重试」并逐个列出路径；退出 7 发生在
#      任何 PUT 之前，中止时远端零 PUT（此点与平台「逐夹独立成败、部分
#      完成」不同：脚本是整体中止）。
#   5) 逐夹补传缺失文件（远端已一致的夹零传输、判已上传）；每夹传完做
#      全量快照比对核对，通过才算完成。
# 预检与核对适用与服务端相同的四类边界归类（plan §5， 增量确认 R2）：
#   查询失败绝不判远端为空、绝不判核对通过；快照取不全/解析不出按查询
#   失败处理；目标按 <前缀>/<版本文件夹名>/
#   整段匹配，前缀兄弟目录（如 V1.2.0AB）不命中、不受影响。
# 远端比对口径与服务端一致（0.8.1 ，plan §5「远端比对
# 口径」）：列表/信息接口拿到 sha256（字段名 sha2 视同 sha256）按
# sha256 比；拿不到 sha256 时按「甲」比——大小、SHA-1、MD5 三项全等
# 才判一致，任一项为空或取不到判不一致。不逐文件查信息接口（大文件
# 夹太慢）：仅当列表响应确实缺字段、三项凑不齐时才退回逐文件查询。
# 响应里的 JSON 字符串一律先解码转义再比对（见 json_unescape）；字符串
# 含控制字符转义（\n、\u00XX 一类）或不认识的转义时判解析错误——列表
# 侧按查询失败处理、展开侧退出 8（合法文件名不含控制字符）。列表
# 响应结构不完整（中途截断）按查询失败处理。第一次 PUT 之前与全部
# 结束时各复核一次封版状态与清单摘要：传输前发现变化退出 3，结束
# 时发现变化只警告、不改退出码。
# 远端删除在本脚本里结构性不存在：全部 HTTP 请求收敛到单一函数
# http_req，该函数只放行 GET / HEAD / PUT，其他方法在函数内直接拒绝
# 并报错退出；仓库有门禁测试断言该函数之外不出现 HTTP 客户端字样。
# 只依赖 sha256sum/sha1sum/md5sum 与 coreutils 以及单一 HTTP 客户端，不需要 jq/python。
# 超时口径：连接超时 10s；清单/目标/查询类请求总时长上限 120s；PUT 不设
# 总时长（避免误杀大文件慢传输），改用停滞检测（低于 1KB/s 持续 60s 中止）。
#
# 用法：
#   upload_version.sh --kind <正式版本|功能版本> [--only 名1,名2] <批次号>
#   --kind 必填：缺省即参数错误（退出码 1），不再有缺省语义（B8）。
#   --only 按版本文件夹名过滤（逗号分隔），缺省传全部版本文件夹。
#   旧三参数兼容与 --overwrite 均已取消：传入即参数错误（退出码 1）。
#
# 配置（优先级：环境变量 > 同目录 upload_version.conf > 内置默认）：
#   RELAY_BASE       VersionRelay 地址，如 http://<服务地址>:8080（必填）
#   REMOTE_ROOT      远程一级目录名（项目层，必填）
#   LOCAL_BASE_DIR   本地文件基目录，默认 /data/versions；本地目录按存储根
#                    结构镜像：<基>/<REMOTE_ROOT>/<批次>/<类型>/<版本文件夹>/
#   JFROG_URL        Artifactory 地址，如 http://<地址>:8081/artifactory（必填）
#   JFROG_REPO_NAME  目标仓库名（必填；也是 JFROG_TARGET_BASE 默认值的来源）
#   JFROG_TARGET_BASE   本地比对用目标上级目录模板，默认 ${JFROG_REPO_NAME}/；
#                    可用 {批次}、{类型} 占位符；{版本号} 会被专门拒绝。
#                    注意：模板只作与服务端展开结果的比对，不再决定目标。
#   JFROG_TARGET_FORMAL 正式版本覆盖模板（可选，空 = 用 JFROG_TARGET_BASE）
#   JFROG_TARGET_FUNC   功能版本覆盖模板（可选，空 = 用 JFROG_TARGET_BASE）
#   JFROG_USER       JFrog 专用上传账号（仅从环境变量读）
#   JFROG_API_KEY    该账号的 API Key（仅从环境变量读，勿写进配置文件/仓库）
#   注：JFROG_USER / JFROG_API_KEY 含双引号、反斜杠或换行时脚本直接报错
#   退出（退出码 1，点名变量、不回显凭据）——这类字符会破坏凭据写入的
#   凭据配置文件引号结构，不带着坏凭据继续跑。
#
# 退出码：
#   0 成功
#   1 参数 / 配置错误（含 --kind 缺失、--overwrite 传入、--only 名字不在清单中）
#   2 清单拉取失败（含清单格式异常、清单文件名不合法）
#   3 封版状态拒绝（未封版 / 封版中 / 封版异常 / 旧格式封版，文案分开写明）
#   5 本地文件与封版清单校验失败（缺文件或哈希不一致，已点名，不上传）
#   6 JFrog 侧失败（预检查询失败、PUT 失败、上传后核对失败或无法判定）
#   7 远端不一致拦截（整体中止、零 PUT；请联系 JFrog 版本管理员手动删除后重试）
#   8 目标同源校验失败（目标展开接口不可达，或与本地配置展开不一致，零上传）
#   （0.7.0 的退出码 4「下载失败」随下载流程取消而退役，永不复用。）

set -u

SCRIPT_VERSION='0.8.0-m4'

# ---------- 日志（非终端自动关色） ----------
if [ -t 1 ]; then
    C_GREEN=$'\033[0;32m'; C_YELLOW=$'\033[1;33m'; C_RED=$'\033[0;31m'; C_RESET=$'\033[0m'
else
    C_GREEN=''; C_YELLOW=''; C_RED=''; C_RESET=''
fi
log_info()  { printf '%s[INFO]%s %s\n'  "$C_GREEN"  "$C_RESET" "$*"; }
log_warn()  { printf '%s[WARN]%s %s\n'  "$C_YELLOW" "$C_RESET" "$*" >&2; }
log_error() { printf '%s[ERROR]%s %s\n' "$C_RED"    "$C_RESET" "$*" >&2; }

# ---------- 唯一的 HTTP 出口（增量确认 R3） ----------
# 全脚本所有 HTTP 请求都经此函数发出，客户端二进制只在本函数内出现
# （仓库门禁测试逐行断言函数之外无该字样，注释也不例外）。方法白名单
# GET / HEAD / PUT：其他方法（含任何删除类方法）在函数内直接拒绝并
# 报错退出，从结构上杜绝绕过单点拼出删除请求。
# 用法：http_req <方法> <URL> [--auth] [客户端其余参数...]
# --auth 是本函数自己消费的开关（用凭据配置文件发请求），不透传给
# 客户端。其余参数只许是受控的传输选项：方法/配置类选项（-X、
# --request、-K、--config 及其组合短选项形态）在函数内直接拒绝并
# 报错退出——否则调用方借透传参数改方法或塞入额外配置，白名单就
# 形同虚设（M4 复核 M4-4）。
# 退出码/输出约定与直接调用客户端相同（调用方用 -o/-w/-D 落盘取值）。
http_req() {
    local method=$1 url=$2
    shift 2
    case "$method" in
        GET|HEAD|PUT) ;;
        *)
            printf '[ERROR] http_req 拒绝方法 %s：只允许 GET / HEAD / PUT\n' "$method" >&2
            exit 1
            ;;
    esac
    local -a pre=()
    if [ "${1:-}" = '--auth' ]; then
        shift
        if [ -n "${AUTH_CFG:-}" ]; then
            pre=(-K "$AUTH_CFG")
        fi
    fi
    local a
    for a in "$@"; do
        case "$a" in
            -X*|--request|--request=*|-K*|--config|--config=*)
                printf '[ERROR] http_req 拒绝参数 %s：不允许透传方法/配置类选项\n' "$a" >&2
                exit 1
                ;;
            -[a-zA-Z]*)
                case "$a" in
                    *[XK]*)
                        printf '[ERROR] http_req 拒绝参数 %s：不允许透传方法/配置类选项\n' "$a" >&2
                        exit 1
                        ;;
                esac
                ;;
        esac
    done
    curl -sS --request "$method" "${pre[@]}" "$@" "$url"
}

# 测试专用：被 source 时只定义日志与 http_req 后返回，供 harness 断言
# http_req 的方法白名单行为；正常执行不受影响。
if [ "${UPLOAD_VERSION_SOURCE_ONLY:-0}" = "1" ]; then
    return 0 2>/dev/null || exit 0
fi

usage() {
    cat >&2 <<EOF
用法:
  upload_version.sh --kind <正式版本|功能版本> [--only 名1,名2] <批次号>
  --kind 必填：缺省即参数错误；只能是 正式版本 或 功能版本。
  --only 名1,名2：只处理指定的版本文件夹（逗号分隔）；缺省处理全部
    版本文件夹。名字不在封版清单分组中会报错退出 1 并点名。
  --overwrite 已取消：传入即参数错误。本脚本只做首次上传与补传，
    远端不一致时整体中止（退出码 7），不覆盖、不删除远端任何内容。
目标路径以 VersionRelay 服务端展开结果为准（目标同源）：逐文件目标 =
  <展开前缀>/<版本文件夹名>/<相对路径>；脚本本地模板（JFROG_TARGET_BASE，
  默认 \${JFROG_REPO_NAME}/；JFROG_TARGET_FORMAL / JFROG_TARGET_FUNC 可选
  覆盖）只作比对，与服务端不一致退出码 8。模板可用占位符 {批次}、{类型}；
  {版本号} 会被专门拒绝。
配置见脚本同目录 upload_version.conf（样例 upload_version.conf.example），
JFROG_USER / JFROG_API_KEY 只从环境变量读取。
脚本版本: $SCRIPT_VERSION
退出码: 0 成功 / 1 参数或配置 / 2 清单拉取失败 / 3 封版状态拒绝 / 5 本地校验失败 / 6 JFrog 侧失败 / 7 远端不一致拦截 / 8 目标同源校验失败
EOF
}

# ---------- 配置加载 ----------
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
CONF_FILE=${UPLOAD_VERSION_CONF:-"$SCRIPT_DIR/upload_version.conf"}

# 先快照环境变量（环境优先于配置文件）
ENV_RELAY_BASE=${RELAY_BASE:-}
ENV_REMOTE_ROOT=${REMOTE_ROOT:-}
ENV_LOCAL_BASE_DIR=${LOCAL_BASE_DIR:-}
ENV_JFROG_URL=${JFROG_URL:-}
ENV_JFROG_REPO_NAME=${JFROG_REPO_NAME:-}
ENV_JFROG_TARGET_BASE=${JFROG_TARGET_BASE:-}
ENV_JFROG_TARGET_FORMAL=${JFROG_TARGET_FORMAL:-}
ENV_JFROG_TARGET_FUNC=${JFROG_TARGET_FUNC:-}

# 内置默认
RELAY_BASE=''
REMOTE_ROOT=''
LOCAL_BASE_DIR='/data/versions'
JFROG_URL=''
JFROG_REPO_NAME=''
JFROG_TARGET_BASE=''
JFROG_TARGET_FORMAL=''
JFROG_TARGET_FUNC=''

# 解析配置文件（只认白名单键，KEY=VALUE，# 注释；不 source 执行）
if [ -f "$CONF_FILE" ]; then
    while IFS='=' read -r key value || [ -n "$key" ]; do
        key=$(printf '%s' "$key" | tr -d ' \t\r')
        value=$(printf '%s' "$value" | sed -e 's/^[ \t]*//' -e 's/[ \t\r]*$//' -e 's/^"//' -e 's/"$//')
        case "$key" in
            RELAY_BASE|REMOTE_ROOT|LOCAL_BASE_DIR|JFROG_URL|JFROG_REPO_NAME|JFROG_TARGET_BASE|JFROG_TARGET_FORMAL|JFROG_TARGET_FUNC)
                printf -v "$key" '%s' "$value" ;;
            ''|'#'*) : ;;
            *) log_warn "忽略未知配置项: $key" ;;
        esac
    done < "$CONF_FILE"
fi

# 环境变量覆盖配置文件
[ -n "$ENV_RELAY_BASE" ]      && RELAY_BASE=$ENV_RELAY_BASE
[ -n "$ENV_REMOTE_ROOT" ]     && REMOTE_ROOT=$ENV_REMOTE_ROOT
[ -n "$ENV_LOCAL_BASE_DIR" ]  && LOCAL_BASE_DIR=$ENV_LOCAL_BASE_DIR
[ -n "$ENV_JFROG_URL" ]       && JFROG_URL=$ENV_JFROG_URL
[ -n "$ENV_JFROG_REPO_NAME" ] && JFROG_REPO_NAME=$ENV_JFROG_REPO_NAME
[ -n "$ENV_JFROG_TARGET_BASE" ]   && JFROG_TARGET_BASE=$ENV_JFROG_TARGET_BASE
[ -n "$ENV_JFROG_TARGET_FORMAL" ] && JFROG_TARGET_FORMAL=$ENV_JFROG_TARGET_FORMAL
[ -n "$ENV_JFROG_TARGET_FUNC" ]   && JFROG_TARGET_FUNC=$ENV_JFROG_TARGET_FUNC

# 凭据只从环境变量读
JFROG_USER=${JFROG_USER:-}
JFROG_API_KEY=${JFROG_API_KEY:-}

# ---------- 参数 ----------
KIND=''
KIND_GIVEN=0
ONLY_LIST=''
while [ $# -gt 0 ]; do
    case "$1" in
        --kind)
            [ $# -ge 2 ] || { log_error "--kind 缺少取值"; usage; exit 1; }
            KIND=$2; KIND_GIVEN=1; shift 2 ;;
        --kind=*)
            KIND=${1#--kind=}; KIND_GIVEN=1; shift ;;
        --only)
            [ $# -ge 2 ] || { log_error "--only 缺少取值"; usage; exit 1; }
            ONLY_LIST=$2; shift 2 ;;
        --only=*)
            ONLY_LIST=${1#--only=}; shift ;;
        --overwrite)
            log_error "--overwrite 已取消（本脚本只做首次上传与补传，远端不一致时整体中止、不覆盖）"
            usage; exit 1 ;;
        -h|--help)
            usage; exit 0 ;;
        --)
            shift; break ;;
        -*)
            log_error "未知选项: $1"; usage; exit 1 ;;
        *)
            break ;;
    esac
done

if [ "$KIND_GIVEN" -ne 1 ]; then
    log_error "--kind 必填（正式版本 或 功能版本），缺省即参数错误，不再有缺省语义"
    usage
    exit 1
fi
case "$KIND" in
    正式版本|功能版本) : ;;
    *) log_error "版本类型不合法（只能是 正式版本 或 功能版本）: $KIND"; exit 1 ;;
esac
if [ $# -ne 1 ]; then
    log_error "参数个数不对（只需要 <批次号>；旧三参数形式已取消）"
    usage
    exit 1
fi
BATCH=$1

# 批次号入参校验（定版口径：不含中文、不放宽）
if ! [[ $BATCH =~ ^[A-Za-z0-9._-]+$ ]]; then
    log_error "批次号不合法（只允许字母/数字/./_/-）: $BATCH"; exit 1
fi

# ---------- 配置校验（动手前全查完，缺一即 1） ----------
missing=''
[ -n "$RELAY_BASE" ]      || missing="$missing RELAY_BASE"
[ -n "$REMOTE_ROOT" ]     || missing="$missing REMOTE_ROOT"
[ -n "$JFROG_URL" ]       || missing="$missing JFROG_URL"
[ -n "$JFROG_REPO_NAME" ] || missing="$missing JFROG_REPO_NAME"
[ -n "$JFROG_USER" ]      || missing="$missing JFROG_USER(环境变量)"
[ -n "$JFROG_API_KEY" ]   || missing="$missing JFROG_API_KEY(环境变量)"
if [ -n "$missing" ]; then
    log_error "配置缺失:$missing（见 upload_version.conf.example）"
    exit 1
fi

# 凭据字符加固：凭据要写进凭据配置文件的引号串（user = "<user>:<key>"），
# 含双引号、反斜杠或换行会破坏其引号结构（甚至注入额外配置行）。这类
# 凭据直接报错退出：点名是哪个变量、绝不回显凭据本身。
case "$JFROG_USER" in
    *'"'*|*'\'*|*$'\n'*|*$'\r'*)
        log_error "JFROG_USER 含不允许的字符（双引号、反斜杠或换行），无法安全写入凭据配置文件，请更换该凭据后重试"
        exit 1 ;;
esac
case "$JFROG_API_KEY" in
    *'"'*|*'\'*|*$'\n'*|*$'\r'*)
        log_error "JFROG_API_KEY 含不允许的字符（双引号、反斜杠或换行），无法安全写入凭据配置文件，请更换该凭据后重试"
        exit 1 ;;
esac
RELAY_BASE=${RELAY_BASE%/}
JFROG_URL=${JFROG_URL%/}
: "${LOCAL_BASE_DIR:?}" "${REMOTE_ROOT:?}"

# ---------- JFrog 目标模板校验与展开（本地比对用，与服务端同口径子集） ----------
# {版本号} 的专门拒绝文案与服务端 internal/jfrog/targets.go 的
# versionNamePlaceholderMsg 逐字一致。
VERSION_PLACEHOLDER_MSG='路径里不能再写 {版本号}：版本文件夹名会自动追加为目标路径的最后一层（例如 V1.2.0A/），请把路径写到类型层为止。'

# jfrog_segment_ok <段>：目标前缀段的严格字符集（与服务端
# JFrogForbiddenChars 同表）——段含 ; % # { } ( ) [ ] 或空格返回 1。
jfrog_segment_ok() {
    case "$1" in
        *';'*|*'%'*|*'#'*|*'{'*|*'}'*|*'('*|*')'*|*'['*|*']'*|*' '*) return 1 ;;
    esac
    return 0
}

# jfrog_file_segment_ok <段>：文件名段的放宽字符集（与服务端
# JFrogFileForbiddenChars 同表）——版本文件夹之内的文件名段放行空格
# 与括号（真实文件名如「setup (1).exe」），仍拒 ; % # { } [ ]。
jfrog_file_segment_ok() {
    case "$1" in
        *';'*|*'%'*|*'#'*|*'{'*|*'}'*|*'['*|*']'*) return 1 ;;
    esac
    return 0
}

# name_has_format_chars <字符串>：含 Unicode 控制/格式字符返回 0
# （按 UTF-8 字节序列匹配，与服务端 Go 侧 unicode.Cc/Cf + U+2028/U+2029
# 的拒绝口径一致；清单与 0.7.0 版同实现）。
name_has_format_chars() {
    printf '%s' "$1" | LC_ALL=C grep -aq \
        -e "$(printf '\xc2[\x80-\x9f]')" \
        -e "$(printf '\xc2\xad')" \
        -e "$(printf '\xd8\x9c')" \
        -e "$(printf '\xe1\xa0\x8e')" \
        -e "$(printf '\xe2\x80[\x8b-\x8f\xa8\xa9\xaa-\xae]')" \
        -e "$(printf '\xe2\x81[\xa0-\xa4\xa6-\xaf]')" \
        -e "$(printf '\xef\xbb\xbf')" \
        -e "$(printf '\xef\xbf[\xb9-\xbb]')"
}

# validate_template <模板>：合法返回 0；不合法把原因打到 stderr 并返回 1。
# 规则（展开前拒绝，退出码由调用方定为 1）：空、以 / 开头、反斜杠、空段、
# . / .. 段、控制字符、未知/未闭合/空占位符；字面量段过 JFrog 段字符集。
validate_template() {
    local tmpl=$1 i j c cj name closed rest seg lit
    [ -n "$tmpl" ] || { log_error "JFrog 目标模板不能为空"; return 1; }
    case "$tmpl" in
        /*) log_error "JFrog 目标模板不能以 / 开头: $tmpl"; return 1 ;;
        *\\*) log_error "JFrog 目标模板不能含反斜杠: $tmpl"; return 1 ;;
    esac
    if [[ $tmpl == *[[:cntrl:]]* ]]; then
        log_error "JFrog 目标模板含控制字符: $tmpl"; return 1
    fi
    i=0
    while [ $i -lt ${#tmpl} ]; do
        c=${tmpl:i:1}
        if [ "$c" = '{' ]; then
            name=''; closed=0; j=$((i+1))
            while [ $j -lt ${#tmpl} ]; do
                cj=${tmpl:j:1}
                if [ "$cj" = '}' ]; then closed=1; break; fi
                name+=$cj; j=$((j+1))
            done
            [ "$closed" -eq 1 ] || { log_error "JFrog 目标模板含未闭合的花括号: $tmpl"; return 1; }
            if [ -z "$name" ]; then
                log_error "JFrog 目标模板含空占位符 {}，可用占位符只有 {批次}、{类型}: $tmpl"; return 1
            fi
            if [ "$name" = '版本号' ]; then
                log_error "$VERSION_PLACEHOLDER_MSG"; return 1
            fi
            if [ "$name" != '批次' ] && [ "$name" != '类型' ]; then
                log_error "JFrog 目标模板含未知占位符 {$name}，可用占位符只有 {批次}、{类型}: $tmpl"; return 1
            fi
            i=$((j+1))
        elif [ "$c" = '}' ]; then
            log_error "JFrog 目标模板含未配对的 }: $tmpl"; return 1
        else
            i=$((i+1))
        fi
    done
    rest=${tmpl%/}
    [ -n "$rest" ] || { log_error "JFrog 目标模板不能为空: $tmpl"; return 1; }
    while [ -n "$rest" ]; do
        case "$rest" in
            */*) seg=${rest%%/*}; rest=${rest#*/} ;;
            *) seg=$rest; rest= ;;
        esac
        [ -n "$seg" ] || { log_error "JFrog 目标模板含空路径段: $tmpl"; return 1; }
        if [ "$seg" = '.' ] || [ "$seg" = '..' ]; then
            log_error "JFrog 目标模板含不允许的路径段 $seg: $tmpl"; return 1
        fi
        lit=${seg//\{批次\}/}
        lit=${lit//\{类型\}/}
        if [ -n "$lit" ] && ! jfrog_segment_ok "$lit"; then
            log_error "JFrog 目标模板路径段含 JFrog 路径不允许的字符（; % # { } ( ) [ ] 或空格）: $seg"; return 1
        fi
    done
    return 0
}

# expand_template <模板>：展开 {批次}/{类型} 并逐段复查 JFrog 字符集，
# 结果（归一化为以单个 / 结尾）打到 stdout；失败返回 1（原因已打到 stderr）。
expand_template() {
    local tmpl=$1 out rest seg
    out=${tmpl//\{批次\}/$BATCH}
    out=${out//\{类型\}/$KIND}
    out=${out%/}
    [ -n "$out" ] || { log_error "JFrog 目标模板展开结果为空: $tmpl"; return 1; }
    rest=$out
    while [ -n "$rest" ]; do
        case "$rest" in
            */*) seg=${rest%%/*}; rest=${rest#*/} ;;
            *) seg=$rest; rest= ;;
        esac
        jfrog_segment_ok "$seg" || { log_error "JFrog 目标模板展开后的路径段含 JFrog 路径不允许的字符: $seg（模板: $tmpl）"; return 1; }
    done
    printf '%s/' "$out"
}

# ---------- URL 路径段编码（纯 bash 按字节；保留 / 与 RFC3986 非保留字符） ----------
encode_path() {
    local s=$1 out='' i c hex
    local LC_ALL=C
    for (( i=0; i<${#s}; i++ )); do
        c=${s:i:1}
        case "$c" in
            [a-zA-Z0-9._~/\-]) out+="$c" ;;
            *) printf -v hex '%02X' "'$c"; out+="%$hex" ;;
        esac
    done
    printf '%s' "$out"
}

file_sha256() {
    sha256sum -- "$1" 2>/dev/null | awk '{print $1}'
}

# 甲比对 的本地三项：sha1/md5/大小。
file_sha1() {
    sha1sum -- "$1" 2>/dev/null | awk '{print $1}'
}

file_md5() {
    md5sum -- "$1" 2>/dev/null | awk '{print $1}'
}

file_size() {
    stat -c %s -- "$1" 2>/dev/null || stat -f %z -- "$1" 2>/dev/null
}

# validate_manifest_name <相对路径>：封版清单文件名校验。
# 清单名随后会拼进本地路径与 JFrog 目标路径，穿越名会落到基目录之外、
# 或与预检不同的 JFrog 落点，故在分组/校验之前先毙：以 / 开头、含 ..
# 路径段、含反斜杠、含空路径段一律不合法；含 Unicode 控制/格式字符
# 同样不合法。字符集分层（与服务端同口径）：第一段是版本文件夹名、
# 会成为目标前缀段，用严格集；其后的段是文件名段，用放宽集；无 / 的
# 根文件名本身就是文件名段，用放宽集。合法返回 0，不合法返回 1。
validate_manifest_name() {
    local name=$1 rest seg first=1
    case "$name" in
        /*) return 1 ;;
        *\\*) return 1 ;;
        */) return 1 ;;
    esac
    if name_has_format_chars "$name"; then
        return 1
    fi
    rest=$name
    while [ -n "$rest" ]; do
        case "$rest" in
            */*) seg=${rest%%/*}; rest=${rest#*/} ;;
            *) seg=$rest; rest= ;;
        esac
        [ -n "$seg" ] || return 1
        [ "$seg" != ".." ] || return 1
        if [ $first -eq 1 ] && [ "$name" != "$seg" ]; then
            jfrog_segment_ok "$seg" || return 1
        else
            jfrog_file_segment_ok "$seg" || return 1
        fi
        first=0
    done
    return 0
}

# ---------- JSON 字符串取值与解码（响应形状由对端接口定死，按键名定位） ----------
# 响应里的字符串值可能带转义（M4 复核 M4-1）：Go 的 JSON 编码会
# 把 <、>、& 写成 \u003c 一类，Artifactory 也可能把非 ASCII 写成
# \uXXXX。脚本按原始字节与清单/本地名比对，取到的字符串必须先解码
# 再用，否则带 &、<、> 或中文的名字会对不上（误拦截 / 漏传 / 核对
# 误判）。下面三个函数配合：按转义容忍的模式取原始内容、再纯 bash
# 按字节解码（不新增 jq 等外部依赖）。
JSON_VAL_RE='"(\\.|[^"\\])*"'

# json_str_raw <文本> <键>：取第一个 "<键>": "<字符串>" 的原始
# （未解码）内容打到 stdout；取不到输出空串。
json_str_raw() {
    printf '%s' "$1" | grep -oE "\"$2\"[[:space:]]*:[[:space:]]*$JSON_VAL_RE" | head -n 1 \
        | sed -e 's/^"[^"]*"[[:space:]]*:[[:space:]]*"//' -e 's/"$//'
}

# utf8_emit <码点>：把 Unicode 码点按 UTF-8 编码打到 stdout。
utf8_emit() {
    local cp=$1
    if [ $cp -lt 128 ]; then
        printf "\\$(printf '%03o' $cp)"
    elif [ $cp -lt 2048 ]; then
        printf "\\$(printf '%03o' $((192 + cp/64)))\\$(printf '%03o' $((128 + cp%64)))"
    elif [ $cp -lt 65536 ]; then
        printf "\\$(printf '%03o' $((224 + cp/4096)))\\$(printf '%03o' $((128 + (cp/64)%64)))\\$(printf '%03o' $((128 + cp%64)))"
    else
        printf "\\$(printf '%03o' $((240 + cp/262144)))\\$(printf '%03o' $((128 + (cp/4096)%64)))\\$(printf '%03o' $((128 + (cp/64)%64)))\\$(printf '%03o' $((128 + cp%64)))"
    fi
}

# json_unescape <原始字符串内容>：解码 \" \\ \/ 与 \uXXXX（含代理
# 对）后打到 stdout。控制字符转义（\n \t \r \b \f，以及解码出控制
# 字符的 \u00XX）、不认识的转义、畸形的 \u、结尾孤悬的反斜杠一律
# 判解析错误：不输出、向 stderr 报明并返回 1（合法文件名不含控制
# 字符，这类响应只能是损坏或伪造，绝不原样放过）。调用方按所在侧
# 处理：列表侧判查询失败、展开侧退出 8。
json_unescape() {
    local s=$1 out='' i c n hex hex2 cp cp2
    local LC_ALL=C
    i=0
    while [ $i -lt ${#s} ]; do
        c=${s:i:1}
        if [ "$c" != '\' ]; then out+=$c; i=$((i+1)); continue; fi
        n=${s:i+1:1}
        case "$n" in
            '"'|'\'|'/') out+=$n; i=$((i+2)) ;;
            u)
                hex=${s:i+2:4}
                if [[ ! $hex =~ ^[0-9a-fA-F]{4}$ ]]; then
                    printf '[ERROR] json_unescape: 畸形的 \\u 转义，判解析错误\n' >&2
                    return 1
                fi
                cp=$((16#$hex))
                if [ $cp -ge 55296 ] && [ $cp -le 56319 ] && [ "${s:i+6:2}" = '\u' ]; then
                    hex2=${s:i+8:4}
                    if [[ $hex2 =~ ^[0-9a-fA-F]{4}$ ]]; then
                        cp2=$((16#$hex2))
                        if [ $cp2 -ge 56320 ] && [ $cp2 -le 57343 ]; then
                            cp=$(( 65536 + (cp - 55296) * 1024 + (cp2 - 56320) ))
                            out+=$(utf8_emit $cp); i=$((i+12)); continue
                        fi
                    fi
                fi
                if [ $cp -lt 32 ]; then
                    printf '[ERROR] json_unescape: \\u 转义解码出控制字符，判解析错误\n' >&2
                    return 1
                fi
                out+=$(utf8_emit $cp); i=$((i+6))
                ;;
            *)
                printf '[ERROR] json_unescape: 不认识或非法的转义 \\%s，判解析错误\n' "$n" >&2
                return 1
                ;;
        esac
    done
    printf '%s' "$out"
}

# json_string <文件> <键>：取第一个 "<键>": "<值>" 的解码后字符串值
# 打到 stdout（取不到输出空串、返回 0；值含非法转义时解码判错、
# 返回 1 且不输出，调用方必须检查）。
json_string() {
    json_unescape "$(json_str_raw "$(cat "$1")" "$2")"
}

# json_complete <文件>：响应体是结构完整的 JSON 返回 0，否则返回 1
# （中途截断/括号不配平/字符串未闭合）。列表响应被截断时已解析出的
# 部分绝不能当全量用（M4 复核 M4-5），调用方先过这道检查。
# 按字节扫描：UTF-8 多字节序列里不会出现 ASCII 引号/反斜杠字节，
# 故字符串状态跟踪按字节做是安全的。
json_complete() {
    awk '
        BEGIN { depth=0; instr=0; esc=0 }
        {
            n=length($0)
            for (i=1; i<=n; i++) {
                ch=substr($0, i, 1)
                if (instr) {
                    if (esc) esc=0
                    else if (ch=="\\") esc=1
                    else if (ch=="\"") instr=0
                } else {
                    if (ch=="\"") instr=1
                    else if (ch=="{" || ch=="[") depth++
                    else if (ch=="}" || ch=="]") { depth--; if (depth<0) exit 1 }
                }
            }
        }
        END { exit !(depth==0 && !instr) }
    ' "$1"
}

# ---------- 工作目录与凭据文件 ----------
TMPDIR_WORK=$(mktemp -d)
# 凭据文件就在工作目录里：所有 exit 路径（EXIT trap）与 INT / TERM
# 信号下都必须删干净（M4 复核 M4-4）。
cleanup_workdir() { rm -rf -- "$TMPDIR_WORK"; }
trap cleanup_workdir EXIT
trap 'cleanup_workdir; exit 130' INT
trap 'cleanup_workdir; exit 143' TERM

# JFrog 凭据改走凭据配置文件：命令行参数会把 user:key 写进进程 argv，
# ps 即可见明文。改为在 mktemp 工作目录内生成权限 600 的配置文件、
# 请求时 -K 读取；脚本退出时 trap 删除整个工作目录，配置文件随之删除，
# 凭据不出现在任何进程的 argv 中。凭据含双引号/反斜杠/换行时已在前面
# 的「凭据字符加固」检查中直接报错退出，不会走到这里。
AUTH_CFG="$TMPDIR_WORK/jfrog.authcfg"
( umask 077; printf 'user = "%s:%s"\n' "$JFROG_USER" "$JFROG_API_KEY" > "$AUTH_CFG" )
chmod 600 "$AUTH_CFG"

REL_PATH="$REMOTE_ROOT/$BATCH/$KIND"
LOCAL_DIR="$LOCAL_BASE_DIR/$REL_PATH"

# ---------- 1) 目标展开接口：状态门 + 目标同源比对（B8） ----------
TARGETS_BODY="$TMPDIR_WORK/targets.json"
log_info "向 VersionRelay 取服务端展开目标: $REL_PATH"
targets_code=''
attempt=1
while [ $attempt -le 3 ]; do
    targets_code=$(http_req GET "$RELAY_BASE/api/jfrog/targets/expand?path=$(encode_path "$REL_PATH")" \
        --connect-timeout 10 --max-time 120 \
        -o "$TARGETS_BODY" -w '%{http_code}' 2>"$TMPDIR_WORK/relay.err") && break
    targets_code=''
    log_warn "目标展开接口第 $attempt 次请求失败: $(cat "$TMPDIR_WORK/relay.err")"
    attempt=$((attempt+1))
    [ $attempt -le 3 ] && sleep 2
done
if [ -z "$targets_code" ] || [ "$targets_code" != "200" ]; then
    # 同源保证宁可不传也不能传错地方：接口不可达绝不回退本地配置拼目标。
    log_error "目标展开接口不可达或返回异常（HTTP ${targets_code:-网络错误}），无法确立服务端目标，已中止（不回退本地配置、未做任何上传）"
    exit 8
fi
if ! json_complete "$TARGETS_BODY"; then
    log_error "目标展开接口返回的响应不完整（疑似中途截断），无法确立服务端目标，已中止（未做任何上传）"
    exit 8
fi

LAYER_STATE=$(json_string "$TARGETS_BODY" state) || {
    log_error "目标展开接口返回的字符串含非法转义（控制字符转义或未知转义），无法确立服务端目标，已中止（未做任何上传）"
    exit 8
}
SERVER_BASE=$(json_string "$TARGETS_BODY" base_prefix) || {
    log_error "目标展开接口返回的字符串含非法转义（控制字符转义或未知转义），无法确立服务端目标，已中止（未做任何上传）"
    exit 8
}
# legacy_sealed 数组内的文件夹名（逐行一个，解码后）。循环不走管道：
# 解码失败要能在主 shell 里直接退出 8，管道子 shell 里做不到。
LEGACY_LIST="$TMPDIR_WORK/legacy.txt"
LEGACY_ARR=$(sed -n 's/.*"legacy_sealed"[[:space:]]*:[[:space:]]*\[\(.*\)\].*/\1/p' "$TARGETS_BODY" | head -n 1)
LEGACY_TOKENS="$TMPDIR_WORK/legacy-tokens.txt"
printf '%s' "$LEGACY_ARR" | grep -oE "$JSON_VAL_RE" > "$LEGACY_TOKENS" || true
: > "$LEGACY_LIST"
while IFS= read -r tok; do
    raw=${tok#\"}; raw=${raw%\"}
    decoded=$(json_unescape "$raw") || {
        log_error "目标展开接口的旧格式封版名单含非法转义，无法确立服务端目标，已中止（未做任何上传）"
        exit 8
    }
    printf '%s\n' "$decoded"
done < "$LEGACY_TOKENS" > "$LEGACY_LIST"
# 服务端逐夹目标（"name" 与 "target_prefix" 成对出现，顺序由服务端结构
# 定死；值解码后写入 TSV）。同样不走管道，解码失败直接退出 8。
SERVER_TARGETS="$TMPDIR_WORK/server-targets.tsv"
SERVER_PAIRS="$TMPDIR_WORK/server-pairs.txt"
grep -oE "\"name\"[[:space:]]*:[[:space:]]*$JSON_VAL_RE[[:space:]]*,[[:space:]]*\"target_prefix\"[[:space:]]*:[[:space:]]*$JSON_VAL_RE" "$TARGETS_BODY" \
    > "$SERVER_PAIRS" || true
: > "$SERVER_TARGETS"
while IFS= read -r pair; do
    pair_name=$(json_unescape "$(json_str_raw "$pair" name)") || {
        log_error "目标展开接口返回的版本文件夹名含非法转义，无法确立服务端目标，已中止（未做任何上传）"
        exit 8
    }
    pair_prefix=$(json_unescape "$(json_str_raw "$pair" target_prefix)") || {
        log_error "目标展开接口返回的目标路径含非法转义，无法确立服务端目标，已中止（未做任何上传）"
        exit 8
    }
    printf '%s\t%s\n' "$pair_name" "$pair_prefix"
done < "$SERVER_PAIRS" > "$SERVER_TARGETS"

server_target_of() {
    awk -F '\t' -v n="$1" '$1==n {print $2; exit}' "$SERVER_TARGETS"
}

# 旧格式封版（0.7.0 第 4 层封版）先于状态判定：任一所辖文件夹带旧封版
# 都拒绝，文案单独写明，引导先在网页一键解除。
if [ -s "$LEGACY_LIST" ]; then
    log_error "该类型层下存在旧格式封版（0.7.0 在版本文件夹级留下的封版记录）：$(paste -sd '、' "$LEGACY_LIST")。脚本拒绝处理旧格式封版，请先在网页对这些版本文件夹使用「一键解除旧版封版」、再在类型层重新封版后重试。"
    exit 3
fi
case "$LAYER_STATE" in
    sealed) : ;;
    abnormal)
        log_error "该类型层处于封版异常状态（封版内容与清单不一致），脚本拒绝上传。请先在网页处理：恢复内容后校验完整性，或整层解封后重新封版。"
        exit 3 ;;
    sealing)
        log_error "该类型层正在封版中，脚本拒绝上传。请等封版完成后再重试。"
        exit 3 ;;
    unsealed|'')
        log_error "该类型层未封版，脚本拒绝上传（先封后传）。请先在网页对类型层「$REL_PATH」封版后再重试。"
        exit 3 ;;
    *)
        log_error "目标展开接口返回未知封版状态: $LAYER_STATE，已中止"
        exit 8 ;;
esac
log_info "封版状态已确认（已封版）"

# 本地模板展开只作比对：与服务端不一致 → 退出 8、零上传。
[ -n "$JFROG_TARGET_BASE" ] || JFROG_TARGET_BASE="${JFROG_REPO_NAME}/"
for tmpl in "$JFROG_TARGET_BASE" "$JFROG_TARGET_FORMAL" "$JFROG_TARGET_FUNC"; do
    [ -n "$tmpl" ] || continue
    validate_template "$tmpl" || exit 1
done
TARGET_TEMPLATE=$JFROG_TARGET_BASE
if [ "$KIND" = '正式版本' ] && [ -n "$JFROG_TARGET_FORMAL" ]; then
    TARGET_TEMPLATE=$JFROG_TARGET_FORMAL
fi
if [ "$KIND" = '功能版本' ] && [ -n "$JFROG_TARGET_FUNC" ]; then
    TARGET_TEMPLATE=$JFROG_TARGET_FUNC
fi
LOCAL_PREFIX=$(expand_template "$TARGET_TEMPLATE") || exit 1
if [ -z "$SERVER_BASE" ]; then
    log_error "目标展开接口未返回展开前缀（base_prefix 为空），无法确立服务端目标，已中止（未做任何上传）"
    exit 8
fi
if [ "$LOCAL_PREFIX" != "$SERVER_BASE" ]; then
    log_error "目标不一致：脚本本地配置展开为 $LOCAL_PREFIX，服务端展开为 $SERVER_BASE（模板: $TARGET_TEMPLATE）。为防传错地方已中止，未做任何上传。请对齐脚本模板配置与网页「JFrog 仓库路径」设置后重试。"
    exit 8
fi
TARGET_PREFIX=$SERVER_BASE
log_info "目标同源比对通过: $TARGET_PREFIX（模板: $TARGET_TEMPLATE）"

# ---------- 2) 拉类型层总清单 ----------
log_info "拉取类型层总清单: $REL_PATH"
MANIFEST_BODY="$TMPDIR_WORK/manifest.txt"
MANIFEST_HDR="$TMPDIR_WORK/manifest.hdr"
http_code=''
attempt=1
while [ $attempt -le 3 ]; do
    http_code=$(http_req GET "$RELAY_BASE/api/manifest?path=$(encode_path "$REL_PATH")" \
        --connect-timeout 10 --max-time 120 \
        -D "$MANIFEST_HDR" -o "$MANIFEST_BODY" -w '%{http_code}' 2>"$TMPDIR_WORK/relay.err") && break
    http_code=''
    log_warn "清单拉取第 $attempt 次失败: $(cat "$TMPDIR_WORK/relay.err")"
    attempt=$((attempt+1))
    [ $attempt -le 3 ] && sleep 2
done
if [ -z "$http_code" ]; then
    log_error "清单拉取失败（网络错误，已重试 3 次）"
    exit 2
fi
if [ "$http_code" != "200" ]; then
    log_error "清单拉取失败（HTTP $http_code）: $(head -c 300 "$MANIFEST_BODY")"
    exit 2
fi
sealed_hdr=$(tr -d '\r' < "$MANIFEST_HDR" | grep -i '^X-Sealed:' | tail -n 1 | awk '{print $2}')
if [ "$sealed_hdr" != "true" ]; then
    log_error "清单接口未确认封版（X-Sealed: ${sealed_hdr:-缺失}），与目标展开接口的封版状态不一致，按未封版拒绝：不上传。路径: $REL_PATH"
    exit 3
fi

# 解析清单：<64 位哈希><2 字符分隔><相对路径>；路径可含空格。
# 条目构成（§1.8）：<版本文件夹名>/<相对路径> 为主体；无 / 的条目是类型层
# 根散文件（进清单受冻结，但永不上传）；清单文件本身不在条目内。
ENTRIES="$TMPDIR_WORK/entries.tsv"
: > "$ENTRIES"
entry_count=0
while IFS= read -r line || [ -n "$line" ]; do
    [ -n "$line" ] || continue
    sum=${line:0:64}
    name=${line:66}
    if ! [[ $sum =~ ^[0-9a-f]{64}$ ]] || [ -z "$name" ]; then
        log_error "清单行格式异常: $line"
        exit 2
    fi
    if [[ $name == *[[:cntrl:]]* ]]; then
        log_error "清单文件名含控制字符，拒绝处理: $line"
        exit 2
    fi
    if ! validate_manifest_name "$name"; then
        log_error "清单文件名不合法（路径穿越或含 JFrog 路径不允许的字符），拒绝处理: $name"
        exit 2
    fi
    printf '%s\t%s\n' "$sum" "$name" >> "$ENTRIES"
    entry_count=$((entry_count+1))
done < "$MANIFEST_BODY"
if [ $entry_count -eq 0 ]; then
    log_error "清单为空（类型层内没有文件？）: $REL_PATH"
    exit 2
fi
log_info "清单共 $entry_count 个文件"
# 清单摘要记下来：首次传输前与结束时各复核一次（见下文），期间被
# 解封/重封（清单变化）要能发现。
MANIFEST_SHA=$(file_sha256 "$MANIFEST_BODY")

# ---------- 分组：第一段 = 版本文件夹名；--only 按版本文件夹名过滤 ----------
GROUPS_FILE="$TMPDIR_WORK/groups.txt"
: > "$GROUPS_FILE"
root_count=0
while IFS=$'\t' read -r sum name; do
    case "$name" in
        */*)
            grp=${name%%/*}
            grep -qxF -- "$grp" "$GROUPS_FILE" || printf '%s\n' "$grp" >> "$GROUPS_FILE"
            ;;
        *)
            root_count=$((root_count+1))
            ;;
    esac
done < "$ENTRIES"
group_count=$(grep -c '' "$GROUPS_FILE" || true)
if [ "$root_count" -gt 0 ]; then
    log_info "类型层根下有 $root_count 个散文件（已随封版冻结，但不属于任何版本文件夹，按规则不上传）"
fi
if [ "$group_count" -eq 0 ]; then
    log_error "清单中没有可上传的版本文件夹（只有根散文件），无文件可传"
    exit 1
fi

SELECTED_GROUPS="$TMPDIR_WORK/selected-groups.txt"
if [ -n "$ONLY_LIST" ]; then
    : > "$SELECTED_GROUPS"
    only_rest=$ONLY_LIST
    while [ -n "$only_rest" ]; do
        case "$only_rest" in
            *,*) only_name=${only_rest%%,*}; only_rest=${only_rest#*,} ;;
            *) only_name=$only_rest; only_rest= ;;
        esac
        if ! grep -qxF -- "$only_name" "$GROUPS_FILE"; then
            # 在服务端目标里有、但清单里没有条目的，是空文件夹：给提示
            # 跳过、不报错（M4 复核非阻塞项）；两边都没有的才是
            # 名字写错，退出 1 并列出可选名。
            if awk -F '\t' -v n="$only_name" '$1==n {f=1} END {exit !f}' "$SERVER_TARGETS"; then
                log_info "--only 指定的版本文件夹 $only_name 在封版清单中没有文件（空文件夹），跳过不处理"
                continue
            fi
            log_error "--only 指定的版本文件夹不在清单分组中: $only_name（可选: $(paste -sd '、' "$GROUPS_FILE")）"
            exit 1
        fi
        grep -qxF -- "$only_name" "$SELECTED_GROUPS" || printf '%s\n' "$only_name" >> "$SELECTED_GROUPS"
    done
    if [ ! -s "$SELECTED_GROUPS" ]; then
        log_info "--only 指定的版本文件夹均为空文件夹，没有文件可传"
        exit 0
    fi
    log_info "--only 生效：只处理版本文件夹: $(paste -sd '、' "$SELECTED_GROUPS")"
else
    cp -- "$GROUPS_FILE" "$SELECTED_GROUPS"
fi

# 所选版本文件夹的服务端目标逐个与本地展开核对（base + 文件夹名 + /），
# 任一不一致同样按目标不一致处理（退出 8）。
while IFS= read -r grp; do
    st=$(server_target_of "$grp")
    if [ -z "$st" ]; then
        log_error "目标展开接口未返回版本文件夹 $grp 的目标路径，无法确立其目标，已中止（未做任何上传）"
        exit 8
    fi
    if [ "$st" != "$TARGET_PREFIX$grp/" ]; then
        log_error "版本文件夹 $grp 的目标不一致：服务端为 $st，本地展开为 $TARGET_PREFIX$grp/。已中止，未做任何上传。"
        exit 8
    fi
done < "$SELECTED_GROUPS"

# ---------- 3) 按封版清单校验本地文件（一致性基准， B8） ----------
# build_slice <版本文件夹名>：把该夹的清单条目写成 <夹内相对路径>\t<哈希>
build_slice() {
    awk -F '\t' -v p="$1/" 'index($2, p)==1 {print substr($2, length(p)+1) "\t" $1}' "$ENTRIES" > "$TMPDIR_WORK/slice-$1.tsv"
}

log_info "按封版清单校验本地文件（基目录: $LOCAL_DIR）..."
local_bad=0
while IFS= read -r grp; do
    build_slice "$grp"
    while IFS=$'\t' read -r rel sum; do
        f="$LOCAL_DIR/$grp/$rel"
        if [ ! -f "$f" ]; then
            log_error "本地缺文件: $grp/$rel"
            local_bad=1
        elif [ "$(file_sha256 "$f")" != "$sum" ]; then
            log_error "本地文件与封版清单哈希不一致: $grp/$rel"
            local_bad=1
        fi
    done < "$TMPDIR_WORK/slice-$grp.tsv"
    # 清单外的本地文件只提示、不上传（本地磁盘内容不得绕过清单成为上传依据）
    if [ -d "$LOCAL_DIR/$grp" ]; then
        (cd "$LOCAL_DIR/$grp" && find . -type f | sed 's|^\./||' | LC_ALL=C sort) > "$TMPDIR_WORK/local-files.txt" 2>/dev/null || :
        cut -f1 "$TMPDIR_WORK/slice-$grp.tsv" | LC_ALL=C sort > "$TMPDIR_WORK/slice-names.txt"
        extra_local=$(comm -23 "$TMPDIR_WORK/local-files.txt" "$TMPDIR_WORK/slice-names.txt" | grep -c '' || true)
        if [ "$extra_local" -gt 0 ]; then
            log_info "版本文件夹 $grp 本地有 $extra_local 个清单外文件，不在封版清单内，不上传"
        fi
    fi
done < "$SELECTED_GROUPS"
if [ "$local_bad" -ne 0 ]; then
    log_error "本地文件与封版清单不一致（见上），已中止：不上传。请先把本地文件恢复到与封版清单一致（例如从中转站重新下载该类型层）后重试。"
    exit 5
fi
log_info "本地文件校验通过"

# ---------- 远端快照与分类（与服务端 §5 同口径） ----------
# remote_snapshot <文件夹目标前缀> <输出文件>
# 输出 TSV：<夹内相对路径>\t<sha256>\t<sha1>\t<md5>\t<size>（取不到的
# 字段为空串；sha256 字段名作 sha2 时视同 sha256）。
# 返回 0 = 成功（输出为空文件表示远端为空，含目标目录不存在的 404）；
# 返回 1 = 查询失败（网络错误/非 200/响应不可解析）——绝不把查询失败
# 当作远端为空。列表接口按整段前缀取数，前缀兄弟目录不会混入；返回的
# 条目路径以所查目录为根，天然满足前缀边界（§5 边界 4）。
remote_snapshot() {
    local prefix=$1 out=$2
    local enc body code attempt chunk uri sha sha1 md5 size
    enc=$(encode_path "$prefix")
    body="$TMPDIR_WORK/snapshot.json"
    : > "$out"
    code=''
    attempt=1
    while [ $attempt -le 3 ]; do
        code=$(http_req GET "$JFROG_URL/api/storage/$enc?list&deep=1" --auth \
            --connect-timeout 10 --max-time 120 \
            -o "$body" -w '%{http_code}' 2>/dev/null) || code='000'
        case "$code" in
            200|404) break ;;
        esac
        attempt=$((attempt+1))
        [ $attempt -le 3 ] && sleep 2
    done
    if [ "$code" = "404" ]; then
        return 0
    fi
    if [ "$code" != "200" ]; then
        return 1
    fi
    # 响应被中途截断时结构不完整：已解析出的部分绝不当全量（M4-5），
    # 按查询失败处理。
    if ! json_complete "$body"; then
        return 1
    fi
    # 按 "uri" 切块逐条解析：每块是该条目对象的剩余字段。循环不走
    # 管道：uri 解码失败（非法转义）要能让本函数按查询失败返回 1，
    # 管道子 shell 里做不到。
    local chunks="$TMPDIR_WORK/snapshot-chunks.txt"
    sed 's/"uri"/\n"uri"/g' "$body" > "$chunks"
    while IFS= read -r chunk || [ -n "$chunk" ]; do
        case "$chunk" in
            '"uri"'*) : ;;
            *) continue ;;
        esac
        case "$chunk" in
            *'"folder"'*:[[:space:]]*true*) continue ;;
        esac
        uri=$(json_unescape "$(json_str_raw "$chunk" uri)") || return 1
        [ -n "$uri" ] || continue
        case "$uri" in
            *'://'*) continue ;;   # 顶层对象自身的绝对地址，不是文件条目
        esac
        uri=${uri#/}
        [ -n "$uri" ] || continue
        sha=$(printf '%s' "$chunk" | sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' | head -n 1 | tr 'A-F' 'a-f')
        if [ -z "$sha" ]; then
            sha=$(printf '%s' "$chunk" | sed -n 's/.*"sha2"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' | head -n 1 | tr 'A-F' 'a-f')
        fi
        sha1=$(printf '%s' "$chunk" | sed -n 's/.*"sha1"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' | head -n 1 | tr 'A-F' 'a-f')
        md5=$(printf '%s' "$chunk" | sed -n 's/.*"md5"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' | head -n 1 | tr 'A-F' 'a-f')
        size=$(printf '%s' "$chunk" | sed -n 's/.*"size"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' | head -n 1)
        printf '%s\t%s\t%s\t%s\t%s\n' "$uri" "$sha" "$sha1" "$md5" "$size" >> "$out"
    done < "$chunks"
    return 0
}

# query_file_info <完整目标相对路径>：向 stdout 输出一行：
#   MISSING（404）/ FAIL（查询失败，或响应里一个哈希字段都解析不出）/
#   OK\t<sha256>\t<sha1>\t<md5>\t<size>（字段取不到时为空串；sha256
#   字段名作 sha2 时视同 sha256）。信息接口的响应把校验和放在
#   checksums 对象里、大小在顶层 size。
query_file_info() {
    local target=$1 enc body code attempt sha sha1 md5 size
    enc=$(encode_path "$target")
    body="$TMPDIR_WORK/fileinfo.json"
    attempt=1
    while [ $attempt -le 3 ]; do
        code=$(http_req GET "$JFROG_URL/api/storage/$enc" --auth \
            --connect-timeout 10 --max-time 60 \
            -o "$body" -w '%{http_code}' 2>/dev/null) || code='000'
        if [ "$code" = "200" ]; then
            if grep -Eq '"(sha256|sha2|sha1|md5)"[[:space:]]*:' "$body"; then
                sha=$(sed -n 's/.*"sha256"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' "$body" | head -n 1 | tr 'A-F' 'a-f')
                if [ -z "$sha" ]; then
                    sha=$(sed -n 's/.*"sha2"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' "$body" | head -n 1 | tr 'A-F' 'a-f')
                fi
                sha1=$(sed -n 's/.*"sha1"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' "$body" | head -n 1 | tr 'A-F' 'a-f')
                md5=$(sed -n 's/.*"md5"[[:space:]]*:[[:space:]]*"\([0-9a-fA-F]*\)".*/\1/p' "$body" | head -n 1 | tr 'A-F' 'a-f')
                size=$(sed -n 's/.*"size"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$body" | head -n 1)
                printf 'OK\t%s\t%s\t%s\t%s\n' "$sha" "$sha1" "$md5" "$size"
            else
                printf 'FAIL\n'
            fi
            return 0
        elif [ "$code" = "404" ]; then
            printf 'MISSING\n'
            return 0
        fi
        attempt=$((attempt+1))
        [ $attempt -le 3 ] && sleep 2
    done
    printf 'FAIL\n'
}

# remote_match <版本文件夹名> <夹内相对路径> <期望 sha256>：向 stdout
# 输出 的比对结论 MATCH / DIFFERENT / MISSING / FAIL。
# 顺序：快照行有 sha256 按 sha256 比；无 sha256 且三项齐全按甲比；
# 三项凑不齐才退回逐文件信息查询（口径：不逐文件查是默认、缺字段
# 才退回），信息侧拿到 sha256 仍按 sha256 比、否则按甲比；三项任一
# 为空或取不到判 DIFFERENT（§5 边界 3 的精神：未知不当一致）。
remote_match() {
    local grp=$1 rel=$2 want=$3
    local remote="$TMPDIR_WORK/remote-$grp.tsv"
    local row rsha rsha1 rmd5 rsize info
    row=$(awk -F '\t' -v n="$rel" '$1==n {print; exit}' "$remote")
    if [ -z "$row" ]; then
        printf 'MISSING'
        return 0
    fi
    rsha=$(printf '%s' "$row" | cut -f2)
    rsha1=$(printf '%s' "$row" | cut -f3)
    rmd5=$(printf '%s' "$row" | cut -f4)
    rsize=$(printf '%s' "$row" | cut -f5)
    if [ -z "$rsha" ] && { [ -z "$rsha1" ] || [ -z "$rmd5" ] || [ -z "$rsize" ]; }; then
        info=$(query_file_info "$TARGET_PREFIX$grp/$rel")
        case "$info" in
            FAIL) printf 'FAIL'; return 0 ;;
            MISSING) printf 'MISSING'; return 0 ;;
        esac
        rsha=$(printf '%s' "$info" | cut -f2)
        rsha1=$(printf '%s' "$info" | cut -f3)
        rmd5=$(printf '%s' "$info" | cut -f4)
        rsize=$(printf '%s' "$info" | cut -f5)
    fi
    if [ -n "$rsha" ]; then
        if [ "$rsha" = "$want" ]; then printf 'MATCH'; else printf 'DIFFERENT'; fi
        return 0
    fi
    # (0.8.2) — verbatim the Go tripleEqual rule: the real
    # CLI 1.39.7 `rt search` returns NO size field for a 0-byte
    # artifact. A missing size counts as 0 ONLY when both remote
    # checksums equal the empty-content standard values — the two
    # checksums together prove the content is empty, so this
    # derives a size from checksums rather than loosening the
    # comparison. Any other missing size stays DIFFERENT.
    if [ -z "$rsize" ] \
        && [ "$rsha1" = "da39a3ee5e6b4b0d3255bfef95601890afd80709" ] \
        && [ "$rmd5" = "d41d8cd98f00b204e9800998ecf8427e" ]; then
        rsize=0
    fi
    if [ -z "$rsha1" ] || [ -z "$rmd5" ] || [ -z "$rsize" ]; then
        printf 'DIFFERENT'
        return 0
    fi
    if [ "$rsha1" = "$(file_sha1 "$LOCAL_DIR/$grp/$rel")" ] \
        && [ "$rmd5" = "$(file_md5 "$LOCAL_DIR/$grp/$rel")" ] \
        && [ "$rsize" = "$(file_size "$LOCAL_DIR/$grp/$rel")" ]; then
        printf 'MATCH'
    else
        printf 'DIFFERENT'
    fi
}

# target_matches <完整目标相对路径> <本地文件> <期望 sha256>：PUT 后
# 的单文件重查（403 处置与失败复查共用）。返回 0 = 一致（口径同
# remote_match：先 sha256、后甲）；1 = 不一致或远端不存在；
# 2 = 查询失败（无法判定）。
target_matches() {
    local target=$1 src=$2 want=$3
    local info sha sha1 md5 size
    info=$(query_file_info "$target")
    case "$info" in
        FAIL) return 2 ;;
        MISSING) return 1 ;;
    esac
    sha=$(printf '%s' "$info" | cut -f2)
    sha1=$(printf '%s' "$info" | cut -f3)
    md5=$(printf '%s' "$info" | cut -f4)
    size=$(printf '%s' "$info" | cut -f5)
    if [ -n "$sha" ]; then
        [ "$sha" = "$want" ]
        return $?
    fi
    # (0.8.2) — same rule as remote_match above: a missing
    # size counts as 0 only when both remote checksums are the
    # empty-content standard values.
    if [ -z "$size" ] \
        && [ "$sha1" = "da39a3ee5e6b4b0d3255bfef95601890afd80709" ] \
        && [ "$md5" = "d41d8cd98f00b204e9800998ecf8427e" ]; then
        size=0
    fi
    if [ -z "$sha1" ] || [ -z "$md5" ] || [ -z "$size" ]; then
        return 1
    fi
    [ "$sha1" = "$(file_sha1 "$src")" ] && [ "$md5" = "$(file_md5 "$src")" ] && [ "$size" = "$(file_size "$src")" ]
}

# classify_folder <版本文件夹名>：用 slice-*.tsv 与 remote-*.tsv 生成
# cls-<grp>.missing / .different / .extra 三个清单文件（夹内相对路径）。
# 比对走 remote_match（sha256 优先、缺失按甲、字段凑不齐才逐文件
# 复查）；复查失败返回 1（调用方按查询失败退出）。
classify_folder() {
    local grp=$1
    local slice="$TMPDIR_WORK/slice-$grp.tsv" remote="$TMPDIR_WORK/remote-$grp.tsv"
    local missing="$TMPDIR_WORK/cls-$grp.missing"
    local different="$TMPDIR_WORK/cls-$grp.different"
    local extra="$TMPDIR_WORK/cls-$grp.extra"
    : > "$missing"; : > "$different"; : > "$extra"
    local rel sum verdict
    while IFS=$'\t' read -r rel sum; do
        verdict=$(remote_match "$grp" "$rel" "$sum")
        case "$verdict" in
            FAIL) return 1 ;;
            MISSING) printf '%s\n' "$rel" >> "$missing" ;;
            DIFFERENT) printf '%s\n' "$rel" >> "$different" ;;
        esac
    done < "$slice"
    while IFS=$'\t' read -r rel _; do
        if ! awk -F '\t' -v n="$rel" '$1==n {f=1} END {exit !f}' "$slice"; then
            printf '%s\n' "$rel" >> "$extra"
        fi
    done < "$remote"
    return 0
}

# folder_class <版本文件夹名>：在 classify_folder 之后给出分类：
# blocked（有不一致或清单外文件）/ empty（远端为空）/ resume（远端是
# 清单真子集）/ consistent（完全一致）。
folder_class() {
    local grp=$1
    if [ -s "$TMPDIR_WORK/cls-$grp.different" ] || [ -s "$TMPDIR_WORK/cls-$grp.extra" ]; then
        printf 'blocked'
    elif [ ! -s "$TMPDIR_WORK/remote-$grp.tsv" ]; then
        printf 'empty'
    elif [ -s "$TMPDIR_WORK/cls-$grp.missing" ]; then
        printf 'resume'
    else
        printf 'consistent'
    fi
}

# ---------- 4) 全部所选夹先预检，确认无一拦截才开始传输 ----------
CLASSES="$TMPDIR_WORK/classes.tsv"
: > "$CLASSES"
blocked_any=0
log_info "远端预检（全部所选版本文件夹先检完才开始传输）..."
while IFS= read -r grp; do
    if ! remote_snapshot "$TARGET_PREFIX$grp/" "$TMPDIR_WORK/remote-$grp.tsv"; then
        log_error "远端预检查询失败（版本文件夹 $grp，目标 $TARGET_PREFIX$grp/）：无法判定远端状态，已中止，未做任何上传"
        exit 6
    fi
    if ! classify_folder "$grp"; then
        log_error "远端预检复查失败（版本文件夹 $grp）：无法判定远端状态，已中止，未做任何上传"
        exit 6
    fi
    cls=$(folder_class "$grp")
    printf '%s\t%s\n' "$grp" "$cls" >> "$CLASSES"
    case "$cls" in
        blocked) blocked_any=1 ;;
        consistent) log_info "预检 $grp：远端已与清单完全一致，将判已上传（零传输）" ;;
        resume) log_info "预检 $grp：远端已有部分文件且全部一致，将补传缺失的 $(grep -c '' "$TMPDIR_WORK/cls-$grp.missing") 个文件" ;;
        empty) log_info "预检 $grp：远端为空，将全量上传" ;;
    esac
done < "$SELECTED_GROUPS"

if [ "$blocked_any" -ne 0 ]; then
    # 退出 7 必须发生在任何 PUT 之前：到这里为止脚本没有发过一个 PUT。
    log_error "远端存在与封版清单不一致的内容，脚本不覆盖、不删除，整体中止（未做任何上传）："
    while IFS=$'\t' read -r grp cls; do
        [ "$cls" = "blocked" ] || continue
        printf '  版本文件夹: %s（目标: %s）\n' "$grp" "$TARGET_PREFIX$grp/" >&2
        while IFS= read -r rel; do
            printf '    内容不一致: %s\n' "$TARGET_PREFIX$grp/$rel" >&2
        done < "$TMPDIR_WORK/cls-$grp.different"
        while IFS= read -r rel; do
            printf '    清单外文件: %s\n' "$TARGET_PREFIX$grp/$rel" >&2
        done < "$TMPDIR_WORK/cls-$grp.extra"
    done < "$CLASSES"
    log_error "请联系 JFrog 版本管理员手动删除以下路径后重试（删除上面列出的不一致/清单外文件，或整夹目标路径）"
    exit 7
fi

# ---------- 4.5) 首次传输前复核封版状态与清单摘要 ----------
# 预检可能耗时很久；第一次 PUT 之前再取一次封版状态与清单摘要，与
# 开始时不同（期间被解封/重新封版）就按封版状态拒绝退出 3，不把
# 文件传给一个已经作废的版本。全部一致（零传输）时无需复核。
if awk -F '\t' '$2=="empty" || $2=="resume" {f=1} END {exit !f}' "$CLASSES"; then
    log_info "首次传输前复核封版状态与清单摘要..."
    RE_TARGETS="$TMPDIR_WORK/targets-recheck.json"
    RE_MANIFEST="$TMPDIR_WORK/manifest-recheck.txt"
    re_code=$(http_req GET "$RELAY_BASE/api/jfrog/targets/expand?path=$(encode_path "$REL_PATH")" \
        --connect-timeout 10 --max-time 60 \
        -o "$RE_TARGETS" -w '%{http_code}' 2>/dev/null) || re_code='000'
    if [ "$re_code" != "200" ] || ! json_complete "$RE_TARGETS"; then
        log_error "传输前复核失败：目标展开接口不可达或响应不完整（HTTP ${re_code:-网络错误}），无法确认封版状态未变，已中止（未做任何上传）"
        exit 3
    fi
    re_state=$(json_string "$RE_TARGETS" state) || {
        log_error "传输前复核失败：目标展开接口返回的字符串含非法转义，无法确认封版状态未变，已中止（未做任何上传）"
        exit 3
    }
    if [ "$re_state" != "sealed" ]; then
        log_error "传输前复核：封版状态已由已封版变为 ${re_state:-未知}（期间被解封或重新封版），已中止（未做任何上传）。请确认当前封版状态后重试。"
        exit 3
    fi
    re_code=$(http_req GET "$RELAY_BASE/api/manifest?path=$(encode_path "$REL_PATH")" \
        --connect-timeout 10 --max-time 60 \
        -o "$RE_MANIFEST" -w '%{http_code}' 2>/dev/null) || re_code='000'
    if [ "$re_code" != "200" ]; then
        log_error "传输前复核失败：清单拉取失败（HTTP ${re_code:-网络错误}），无法确认清单未变，已中止（未做任何上传）"
        exit 3
    fi
    if [ "$(file_sha256 "$RE_MANIFEST")" != "$MANIFEST_SHA" ]; then
        log_error "传输前复核：封版清单已变化（期间被解封后重新封版），已中止（未做任何上传）。请按当前封版清单重新运行。"
        exit 3
    fi
    log_info "传输前复核通过（封版状态与清单摘要未变）"
fi

# ---------- 5) 逐夹补传缺失文件 ----------
# put_one <本地文件> <完整目标相对路径> <显示名> <期望 sha256>：
# PUT 直传（重试 3 次）。附带校验和请求头（X-Checksum-Sha256 /
# X-Checksum-Sha1），让 Artifactory 收文件时先校验一遍——其对这两
# 个头的实际处理留 M8 真机确认。PUT 返回 403 单独处置（M4
# 复核 M4-3）：专用账号没有覆盖权限，预检通过后远端被他人写入同
# 路径时 PUT 会被拒；此时不盲目重试，先重查该文件哈希——一致按
# 成功计，不一致返回失败（调用方按退出 6 报出具体文件）。任何 PUT
# 开始之后不再出现退出 7：7 只表示传输开始前的预检拦截。
put_one() {
    local src=$1 target=$2 name=$3 want=$4
    local enc try code sha1 tmrc
    enc=$(encode_path "$target")
    sha1=$(sha1sum -- "$src" 2>/dev/null | awk '{print $1}')
    try=1
    while [ $try -le 3 ]; do
        code=$(http_req PUT "$JFROG_URL/$enc" --auth \
            --connect-timeout 10 --speed-limit 1024 --speed-time 60 \
            -T "$src" \
            -H "X-Checksum-Sha256: $want" -H "X-Checksum-Sha1: $sha1" \
            -o "$TMPDIR_WORK/put.out" -w '%{http_code}' 2>"$TMPDIR_WORK/put.err") || code='000'
        case "$code" in
            200|201)
                return 0
                ;;
            403)
                tmrc=0
                target_matches "$target" "$src" "$want" || tmrc=$?
                if [ "$tmrc" -eq 0 ]; then
                    log_warn "上传被拒（403）但远端内容已一致（sha256 或三项比对），按成功计: $name"
                    return 0
                fi
                if [ "$tmrc" -eq 2 ]; then
                    log_error "上传被拒（403）且重查远端失败，无法判定: $name"
                else
                    log_error "上传被拒（403）且远端内容不一致: $name"
                fi
                return 1
                ;;
        esac
        log_warn "上传第 $try 次失败（$name，HTTP ${code:-网络错误}）: $(cat "$TMPDIR_WORK/put.err")"
        try=$((try+1))
        [ $try -le 3 ] && sleep 2
    done
    log_error "上传失败: $name（已重试 3 次）"
    return 1
}

uploaded_files=0
while IFS=$'\t' read -r grp cls; do
    [ "$cls" = "empty" ] || [ "$cls" = "resume" ] || continue
    while IFS= read -r rel; do
        want=$(awk -F '\t' -v n="$rel" '$1==n {print $2; exit}' "$TMPDIR_WORK/slice-$grp.tsv")
        if ! put_one "$LOCAL_DIR/$grp/$rel" "$TARGET_PREFIX$grp/$rel" "$grp/$rel" "$want"; then
            # PUT 失败处置（§5 B4 口径）：先重查该文件远端内容，一致
            # （sha256 或三项比对）按成功计，不一致才判失败。
            tmrc=0
            target_matches "$TARGET_PREFIX$grp/$rel" "$LOCAL_DIR/$grp/$rel" "$want" || tmrc=$?
            if [ "$tmrc" -eq 0 ]; then
                log_warn "上传请求失败但远端内容已一致，按成功计: $grp/$rel"
            else
                log_error "上传失败且远端内容不一致或无法判定: $grp/$rel（重查结论码: ${tmrc}）"
                exit 6
            fi
        fi
        log_info "上传完成: $grp/$rel → $TARGET_PREFIX$grp/$rel"
        uploaded_files=$((uploaded_files+1))
    done < "$TMPDIR_WORK/cls-$grp.missing"
done < "$CLASSES"

# ---------- 6) 上传后全量快照比对（每夹一次，§5 B4 口径） ----------
log_info "上传后核对（全量快照比对）..."
while IFS= read -r grp; do
    if ! remote_snapshot "$TARGET_PREFIX$grp/" "$TMPDIR_WORK/remote-$grp.tsv"; then
        log_error "上传后核对查询失败（版本文件夹 $grp）：无法判定，不判核对通过"
        exit 6
    fi
    if ! classify_folder "$grp"; then
        log_error "上传后核对复查失败（版本文件夹 $grp）：无法判定，不判核对通过"
        exit 6
    fi
    if [ -s "$TMPDIR_WORK/cls-$grp.missing" ] || [ -s "$TMPDIR_WORK/cls-$grp.different" ] || [ -s "$TMPDIR_WORK/cls-$grp.extra" ]; then
        log_error "上传后核对不通过（版本文件夹 $grp）：缺失 $(grep -c '' "$TMPDIR_WORK/cls-$grp.missing") 个、不一致 $(grep -c '' "$TMPDIR_WORK/cls-$grp.different") 个、清单外 $(grep -c '' "$TMPDIR_WORK/cls-$grp.extra") 个"
        while IFS= read -r rel; do printf '  缺失: %s\n' "$grp/$rel" >&2; done < "$TMPDIR_WORK/cls-$grp.missing"
        while IFS= read -r rel; do printf '  不一致: %s\n' "$grp/$rel" >&2; done < "$TMPDIR_WORK/cls-$grp.different"
        while IFS= read -r rel; do printf '  清单外: %s\n' "$grp/$rel" >&2; done < "$TMPDIR_WORK/cls-$grp.extra"
        exit 6
    fi
    log_info "核对通过: $grp（目标 $TARGET_PREFIX$grp/）"
done < "$SELECTED_GROUPS"

# ---------- 7) 结束复核：期间被解封/重封只警告，不改退出码 ----------
END_TARGETS="$TMPDIR_WORK/targets-end.json"
END_MANIFEST="$TMPDIR_WORK/manifest-end.txt"
end_code=$(http_req GET "$RELAY_BASE/api/jfrog/targets/expand?path=$(encode_path "$REL_PATH")" \
    --connect-timeout 10 --max-time 60 \
    -o "$END_TARGETS" -w '%{http_code}' 2>/dev/null) || end_code='000'
if [ "$end_code" = "200" ] && json_complete "$END_TARGETS"; then
    end_state=$(json_string "$END_TARGETS" state) || end_state=''
    end_m_code=$(http_req GET "$RELAY_BASE/api/manifest?path=$(encode_path "$REL_PATH")" \
        --connect-timeout 10 --max-time 60 \
        -o "$END_MANIFEST" -w '%{http_code}' 2>/dev/null) || end_m_code='000'
    if [ "$end_state" != "sealed" ]; then
        log_warn "注意：运行期间该类型层的封版状态已变为 ${end_state:-未知}（被解封或重新封版）；本次上传内容基于开始时的封版清单，请留意"
    elif [ "$end_m_code" = "200" ] && [ "$(file_sha256 "$END_MANIFEST")" != "$MANIFEST_SHA" ]; then
        log_warn "注意：运行期间该类型层的封版清单已变化（被解封后重新封版）；本次上传内容基于开始时的封版清单，请留意"
    fi
else
    log_warn "结束时封版状态复核未完成（接口不可达或响应不完整），无法确认运行期间封版状态是否有变化"
fi

folder_total=$(grep -c '' "$SELECTED_GROUPS" || true)
log_info "全部完成: $REL_PATH → $TARGET_PREFIX（版本文件夹 $folder_total 个，本次补传 $uploaded_files 个文件，其余远端已一致）"
exit 0
