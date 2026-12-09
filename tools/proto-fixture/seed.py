#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""原型对照种子脚本（0.8.3 立项第一批）。

把设计原型 v2 的假数据灌进一个专用走查实例，使实现界面能与原型在
「同状态、同假数据」下逐状态并排对照。实例位于 ~/workspace/vr-walk/proto/
（vr-walk 下的独立子实例：自己的 storage/data/端口 18098，不动发布闸门
走查套件使用的 WALK_* 夹具）。

假数据口径（原型 publish/browse/admin 页）：
  项目 示例项目；批次 2026Q4 / 2026Q3 / 2026Q2；
  2026Q4 功能版本 = V1.2.0A（106 文件 1.9 GB）/ V1.2.0B（212 文件 1.6 GB）/
  V1.2.0C（98 文件 820 MB），合计 416 文件 4.3 GB；
  账号 demo-user-a=DEMO-USER-A（示例，系统管理员，192.0.2.15）、
       demo-user-b=DEMO-USER-B（示例，版本管理员，192.0.2.21+192.0.2.88)、
       demo-user-c（过渡账号：姓名未补、无 IP)、
       demo-user-d=DEMO-USER-D（示例，版本管理员，192.0.2.28，截图前由 capture 锁定）。

用法（幂等：baseline 会整表重建夹具目录，回到同一基线）：
  seed.py baseline   建树/账号/基础封版与旧版封版/上传人归属，并启动服务
  seed.py phase1     DEMO-USER-B封版 Q4 功能层 → 只传 V1.2.0B → DEMO-USER-A解封
                     （结束态 = 原型 flow=unsealed 状态）
  seed.py phase2     DEMO-USER-A重新封版 → 污染桩远端（B 差 3 哈希+多 2 文件；
                     C 远端 37 文件：32 一致/4 哈希不一致/1 清单外）→
                     以慢速桩重启 → 发起 A/B/C 任务（A 上传中）
  seed.py stop       停服务
大文件用稀疏文件（truncate）造逻辑大小；封版哈希读零页，速度可接受。
时间戳为动态字段：文件 mtime 按原型日期回填；封版/登录时刻为运行时刻，
与原型的差异在图注中注明。
"""
import hashlib
import json
import os
import shutil
import subprocess
import sys
import time
import urllib.request

HOME = os.path.expanduser("~")
FIX = os.path.join(HOME, "workspace", "vr-walk", "proto")
STORAGE = os.path.join(FIX, "storage")
DATA = os.path.join(FIX, "data")
BIN = os.path.join(FIX, "bin")
EXE = os.path.join(BIN, "version-relay")
STUB = os.path.join(BIN, "jfrog")
CFG = os.path.join(FIX, "version-relay.yaml")
STUB_STATE = os.path.join(FIX, "jfrog-state.json")
PIDFILE = os.path.join(FIX, "server.pid")
LOG = os.path.join(FIX, "serve.log")
PORT = 18098
BASE = "http://127.0.0.1:%d" % PORT
TOKENS = os.path.join(FIX, "tokens.json")
# 登录来源 IP 的构造：实现按 §13 在登录时校验来源 IP，而沙箱里浏览器
# 只能从 127.0.0.1 连入（回环地址又被 ParseBinding 拒绝绑定）。夹具的
# 做法是直接铸造会话记录（data/sessions.json），把会话 IP 记为原型里
# 的工位 IP（DEMO-USER-A 192.0.2.15、DEMO-USER-B 192.0.2.21）——等同于「本人先前已
# 从工位机登录」，账号绑定与最近登录字段因此全部保持原型口径；
# 本脚本运行说明与交付报告中如实披露这一构造。
PROJ = "示例项目"
MIB = 1048576
KIB = 1024

PASSWORDS = {
    "demo-user-a": "Proto#2026zs",
    "demo-user-b": "Proto#2026ls",
    "demo-user-c": "Proto#2026ww",
    "demo-user-d": "Proto#2026zl",
}


def sparse(path, size):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        f.truncate(size)


def small(path, data=b"proto fixture\n"):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        f.write(data)


def smalls(folder, count, prefix="data-", size=30 * KIB):
    for i in range(1, count + 1):
        small(os.path.join(folder, "%s%03d.bin" % (prefix, i)),
              (b"proto-%s-%03d\n" % (prefix.encode(), i)) * (size // 16))


def utime_tree(root, ts):
    for dirpath, dirnames, filenames in os.walk(root):
        for name in filenames:
            os.utime(os.path.join(dirpath, name), (ts, ts))
        os.utime(dirpath, (ts, ts))
    os.utime(root, (ts, ts))


def ts(y, mo, d, h, mi):
    import calendar
    # 原型日期按北京时间书写；沙箱为 UTC，mtime 以 UTC 同数值落盘，
    # 界面按本地（UTC）显示即与原型数字一致。
    return calendar.timegm((y, mo, d, h, mi, 0, 0, 0, 0))


def build_tree():
    if os.path.exists(STORAGE):
        shutil.rmtree(STORAGE)
    os.makedirs(STORAGE)
    p = os.path.join(STORAGE, PROJ)

    # ---- 项目根散文件 ----
    sparse(os.path.join(p, "install-guide.docx"), int(2.3 * MIB))
    sparse(os.path.join(p, "release-notes.pdf"), int(1.1 * MIB))

    q4f = os.path.join(p, "2026Q4", "正式版本")
    # V1.2.0A（正式）：2 文件夹 + 5 文件，约 2.1 GB
    a = os.path.join(q4f, "V1.2.0A")
    docs = os.path.join(a, "docs")
    for i in range(1, 12):
        small(os.path.join(docs, "doc-%02d.docx" % i), b"guide\n" * 16000)
    sparse(os.path.join(docs, "manual-full.pdf"), 17 * MIB + 300 * KIB)
    scripts = os.path.join(a, "scripts")
    for i in range(1, 6):
        small(os.path.join(scripts, "step-%d.sh" % i), b"#!/bin/sh\n" * 4800)
    sparse(os.path.join(a, "app-bundle.zip"), 2030 * MIB)
    sparse(os.path.join(a, "patch-tool.exe"), 96 * MIB)
    sparse(os.path.join(a, "install-guide.docx"), int(2.3 * MIB))
    sparse(os.path.join(a, "config-params.xlsx"), 480 * KIB)
    sparse(os.path.join(a, "release-notes.pdf"), int(1.1 * MIB))
    sparse(os.path.join(q4f, "V1.2.0B", "bundle.bin"), 500 * MIB)
    smalls(os.path.join(q4f, "V1.2.0B"), 3, "note-")
    sparse(os.path.join(q4f, "V1.2.0C", "bundle.bin"), 300 * MIB)
    smalls(os.path.join(q4f, "V1.2.0C"), 3, "note-")

    q4g = os.path.join(p, "2026Q4", "功能版本")
    a = os.path.join(q4g, "V1.2.0A")  # 106 文件 1.9 GB
    sparse(os.path.join(a, "app-bundle.zip"), 1800 * MIB)
    sparse(os.path.join(a, "patch-tool.exe"), 96 * MIB)
    sparse(os.path.join(a, "install-guide.docx"), int(2.3 * MIB))
    sparse(os.path.join(a, "data-pack.bin"), 45 * MIB)
    smalls(a, 102)
    b = os.path.join(q4g, "V1.2.0B")  # 212 文件 1.6 GB
    sparse(os.path.join(b, "app-bundle.zip"), 1350 * MIB)
    sparse(os.path.join(b, "data-pack.bin"), 300 * MIB)
    sparse(os.path.join(b, "config-params.xlsx"), 480 * KIB)
    sparse(os.path.join(b, "release-notes.pdf"), int(1.1 * MIB))
    smalls(b, 208)
    c = os.path.join(q4g, "V1.2.0C")  # 98 文件 820 MB
    sparse(os.path.join(c, "patch-tool.exe"), 96 * MIB)
    sparse(os.path.join(c, "data-pack.bin"), 310 * MIB)
    sparse(os.path.join(c, "filler.bin"), 405 * MIB)
    sparse(os.path.join(c, "install-guide.docx"), int(2.3 * MIB))
    sparse(os.path.join(c, "release-notes.pdf"), int(1.1 * MIB))
    smalls(c, 93)

    q3f = os.path.join(p, "2026Q3", "正式版本")  # 2 版本 1.7 GB（封版）
    sparse(os.path.join(q3f, "V1.1.0A", "core.bin"), 900 * MIB)
    smalls(os.path.join(q3f, "V1.1.0A"), 4, "note-")
    sparse(os.path.join(q3f, "V1.1.0B", "core.bin"), 800 * MIB)
    smalls(os.path.join(q3f, "V1.1.0B"), 4, "note-")
    q3g = os.path.join(p, "2026Q3", "功能版本")  # 3 版本 2.2 GB（旧版封版）
    for v in ("V1.1.0A", "V1.1.0B", "V1.1.0C"):
        sparse(os.path.join(q3g, v, "core.bin"), 750 * MIB)
        smalls(os.path.join(q3g, v), 4, "note-")
    q2f = os.path.join(p, "2026Q2", "正式版本")  # 2 版本 1.5 GB（封版）
    sparse(os.path.join(q2f, "V1.0.0A", "core.bin"), 800 * MIB)
    smalls(os.path.join(q2f, "V1.0.0A"), 4, "note-")
    sparse(os.path.join(q2f, "V1.0.0B", "core.bin"), 750 * MIB)
    smalls(os.path.join(q2f, "V1.0.0B"), 4, "note-")
    q2g = os.path.join(p, "2026Q2", "功能版本")  # 2 版本 1.2 GB（封版）
    sparse(os.path.join(q2g, "V1.0.0A", "core.bin"), 620 * MIB)
    smalls(os.path.join(q2g, "V1.0.0A"), 4, "note-")
    sparse(os.path.join(q2g, "V1.0.0B", "core.bin"), 610 * MIB)
    smalls(os.path.join(q2g, "V1.0.0B"), 4, "note-")

    # ---- mtime 回填（批次最近更新与原型一致）----
    utime_tree(os.path.join(p, "2026Q2"), ts(2026, 6, 30, 18, 42))
    utime_tree(os.path.join(p, "2026Q3"), ts(2026, 9, 28, 11, 5))
    utime_tree(os.path.join(p, "2026Q4"), ts(2026, 11, 24, 16, 20))
    os.utime(os.path.join(p, "install-guide.docx"),
             (ts(2026, 11, 20, 10, 12),) * 2)
    os.utime(os.path.join(p, "release-notes.pdf"),
             (ts(2026, 11, 24, 16, 20),) * 2)
    # 版本文件夹页（正式 V1.2.0A）：docs 更新于 2026-11-25 09:31
    os.utime(os.path.join(q4f, "V1.2.0A", "docs"),
             (ts(2026, 11, 25, 9, 31),) * 2)


def write_config():
    os.makedirs(DATA, exist_ok=True)
    with open(CFG, "w", encoding="utf-8") as f:
        f.write("""server:
  listen: "0.0.0.0:%d"
storage:
  root: "%s"
  data_dir: "%s"
session:
  bind_ip: false
jfrog:
  cli_path: "%s"
  repo_name: "example-repo"
  max_streams: 4
space:
  reserve_percent: 1
upload:
  rate_limit_mbps: 0
""" % (PORT, STORAGE, DATA, STUB))
    # JFrog 目标模板：与原型一致的 example-repo/ 前缀（版本文件夹名自动加在最后）
    with open(os.path.join(DATA, "jfrog-targets.json"), "w", encoding="utf-8") as f:
        json.dump({"schema_version": 1, "revision": 1, "default": "example-repo/",
                   "formal_override": "", "func_override": "",
                   "updated_by": "seed", "updated_at": "2026-11-24T15:02:00Z",
                   "updated_via": "seed"}, f, ensure_ascii=False)
    with open(STUB_STATE, "w", encoding="utf-8") as f:
        json.dump({"files": {}, "uploads": 0, "searches": 0}, f)


def server_running():
    try:
        with urllib.request.urlopen(BASE + "/login", timeout=2) as r:
            return r.status == 200
    except Exception:
        return False


def stop_server():
    if os.path.exists(PIDFILE):
        try:
            pid = int(open(PIDFILE).read().strip())
            os.kill(pid, 15)
        except Exception:
            pass
        try:
            os.remove(PIDFILE)
        except OSError:
            pass
    for _ in range(40):
        if not server_running():
            return
        time.sleep(0.25)


def start_server(upload_delay_ms=0):
    stop_server()
    env = dict(os.environ)
    env["JFROG_STUB_STATE"] = STUB_STATE
    if upload_delay_ms:
        env["JFROG_STUB_UPLOAD_DELAY_MS"] = str(upload_delay_ms)
    else:
        env.pop("JFROG_STUB_UPLOAD_DELAY_MS", None)
    with open(LOG, "ab") as log:
        proc = subprocess.Popen([EXE, "serve", "-config", CFG],
                                stdout=log, stderr=log, env=env,
                                cwd=FIX, start_new_session=True)
    with open(PIDFILE, "w") as f:
        f.write(str(proc.pid))
    for _ in range(60):
        if server_running():
            return
        time.sleep(0.5)
    raise RuntimeError("server did not come up; see " + LOG)


def mint_sessions():
    """铸造DEMO-USER-A/DEMO-USER-B的夹具会话（见文件头注），token 写 proto/tokens.json。"""
    import secrets as sec
    doc = users_json()
    by_name = {u["name"]: u for u in doc["users"]}
    now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    records, tokens = [], {}
    for login, ip in (("demo-user-a", "192.0.2.15"), ("demo-user-b", "192.0.2.21")):
        u = by_name[login]
        token = sec.token_urlsafe(32)
        tokens[login] = token
        records.append({
            "id_hash": hashlib.sha256(token.encode()).hexdigest(),
            "username": login,
            "user_version": u["user_version"],
            "csrf_token": sec.token_urlsafe(32),
            "ip": ip,
            "created_at": now,
            "last_seen_at": now,
            "user_id": u["id"],
            "display_name": u.get("display_name", login),
        })
    with open(os.path.join(DATA, "sessions.json"), "w", encoding="utf-8") as f:
        json.dump(records, f, ensure_ascii=False)
    with open(TOKENS, "w", encoding="utf-8") as f:
        json.dump(tokens, f)


def cli(*args, stdin=""):
    args = list(args)
    if args[:2] == ["user", "ip"]:  # user ip <add|list|remove> -config ...
        full = [EXE, "user", "ip", args[2], "-config", CFG] + args[3:]
    elif args[0] == "user":  # user 的子命令各自解析 -config（须在子命令之后）
        full = [EXE, "user", args[1], "-config", CFG] + args[2:]
    else:
        full = [EXE, args[0], "-config", CFG] + args[1:]
    r = subprocess.run(full,
                       input=stdin, capture_output=True, text=True, cwd=FIX)
    if r.returncode != 0:
        raise RuntimeError("cli %s failed: %s%s" % (args, r.stdout, r.stderr))
    return r.stdout.strip()


def users_json():
    with open(os.path.join(DATA, "users.json"), encoding="utf-8") as f:
        return json.load(f)


def save_users(doc):
    with open(os.path.join(DATA, "users.json"), "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=False, indent=2)


def create_accounts():
    for login in ("demo-user-a", "demo-user-b", "demo-user-c", "demo-user-d"):
        cli("useradd", "--password-stdin", login, stdin=PASSWORDS[login] + "\n")
    cli("user", "role", "demo-user-a", "admin")
    cli("user", "name", "demo-user-a", "DEMO-USER-A（示例）")
    cli("user", "name", "demo-user-b", "DEMO-USER-B（示例）")
    cli("user", "name", "demo-user-d", "DEMO-USER-D（示例）")
    cli("user", "ip", "add", "-note", "工位", "demo-user-a", "192.0.2.15")
    cli("user", "ip", "add", "-note", "工位", "demo-user-b", "192.0.2.21")
    cli("user", "ip", "add", "-note", "笔记本", "demo-user-b", "192.0.2.88")
    cli("user", "ip", "add", "-note", "测试机房", "demo-user-d", "192.0.2.28")
    # 过渡标记/最近登录 CLI 无对应参数，直接改 users.json（此时服务未启动）
    doc = users_json()
    last = {"demo-user-a": ("2026-11-25T09:12:00Z", "192.0.2.15"),
            "demo-user-b": ("2026-11-24T18:03:00Z", "192.0.2.88"),
            "demo-user-c": ("2026-11-20T10:40:00Z", "192.0.2.40"),
            "demo-user-d": ("2026-11-22T16:30:00Z", "192.0.2.3")}
    for u in doc["users"]:
        if u["name"] == "demo-user-c":
            u["transition"] = True
        if u["name"] in last:
            u["last_login_at"], u["last_login_ip"] = last[u["name"]]
    save_users(doc)


def file_hashes(path):
    h256, h1, hm = hashlib.sha256(), hashlib.sha1(), hashlib.md5()
    with open(path, "rb") as f:
        while True:
            chunk = f.read(8 * MIB)
            if not chunk:
                break
            h256.update(chunk)
            h1.update(chunk)
            hm.update(chunk)
    return {"sha256": h256.hexdigest(), "sha1": h1.hexdigest(),
            "md5": hm.hexdigest(), "size": os.path.getsize(path)}


def craft_legacy_seals():
    """给 2026Q3/功能版本 三个文件夹造 0.7.0 旧版封版（格式 1 记录+夹内清单）。"""
    import glob as globmod
    layer = os.path.join(STORAGE, PROJ, "2026Q3", "功能版本")
    seals_dir = os.path.join(DATA, "seals")
    os.makedirs(seals_dir, exist_ok=True)
    for v in ("V1.1.0A", "V1.1.0B", "V1.1.0C"):
        folder = os.path.join(layer, v)
        entries = []
        total = 0
        for path in sorted(globmod.glob(os.path.join(folder, "**", "*"),
                                        recursive=True)):
            if os.path.isfile(path):
                rel = os.path.relpath(path, folder).replace(os.sep, "/")
                digest = hashlib.sha256()
                with open(path, "rb") as f:
                    while True:
                        chunk = f.read(8 * MIB)
                        if not chunk:
                            break
                        digest.update(chunk)
                entries.append("%s  %s" % (digest.hexdigest(), rel))
                total += os.path.getsize(path)
        body = "\n".join(entries) + "\n"
        with open(os.path.join(folder, "SHA256SUMS.txt"), "w",
                  encoding="utf-8") as f:
            f.write(body)
        rel = "%s/2026Q3/功能版本/%s" % (PROJ, v)
        key = hashlib.sha256(rel.encode("utf-8")).hexdigest()
        rec = {"rel": rel, "state": "sealed", "sealed_by": "demo-user-b",
               "sealed_at": "2026-09-28T11:05:00Z",
               "manifest_sha256": hashlib.sha256(body.encode("utf-8")).hexdigest(),
               "file_count": len(entries), "total_size": total}
        with open(os.path.join(seals_dir, key + ".json"), "w",
                  encoding="utf-8") as f:
            json.dump(rec, f, ensure_ascii=False, indent=2)


def patch_filemeta():
    """正式 V1.2.0A 的上传人归属（filemeta.json 直改，与真实上传同一存储）。"""
    doc = users_json()
    ids = {u["name"]: u for u in doc["users"]}
    base = "%s/2026Q4/正式版本/V1.2.0A" % PROJ
    owners = {"docs": "demo-user-b", "scripts": "demo-user-a", "app-bundle.zip": "demo-user-a",
              "patch-tool.exe": "demo-user-a", "install-guide.docx": "demo-user-b",
              "release-notes.pdf": "demo-user-b"}
    entries = {}
    for name, login in owners.items():
        path = os.path.join(STORAGE, base, name)
        st = os.stat(path)
        u = ids[login]
        entries["%s/%s" % (base, name)] = {
            "user_id": u["id"], "login": login,
            "name": u.get("display_name", login), "ip": "192.0.2.15",
            "at": "2026-11-25T09:31:00Z",
            "size": st.st_size if os.path.isfile(path) else 0,
            "mod_unix_nano": st.st_mtime_ns}
    with open(os.path.join(DATA, "filemeta.json"), "w", encoding="utf-8") as f:
        json.dump({"entries": entries}, f, ensure_ascii=False)


def run_phase(name, *extra):
    """跑 phase.js（用铸造会话 cookie 驱动，不走登录表单）。"""
    env = dict(os.environ)
    env.update({"VR_WALK_BASE": BASE,
                "VR_WALK_USER": "demo-user-a",
                "VR_WALK_PASS": PASSWORDS["demo-user-a"],
                "VR_PROTO_TOKENS": TOKENS,
                "NODE_PATH": os.path.join(HOME, "workspace", "version-relay",
                                          "tools", "walk", "node_modules")})
    r = subprocess.run(["node", os.path.join(os.path.dirname(
        os.path.abspath(__file__)), "phase.js"), name] + list(extra),
        env=env, capture_output=True, text=True)
    sys.stdout.write(r.stdout)
    sys.stderr.write(r.stderr)
    if r.returncode != 0:
        raise RuntimeError("phase %s failed" % name)


def baseline():
    stop_server()
    if os.path.exists(DATA):
        shutil.rmtree(DATA)
    os.makedirs(DATA)
    build_tree()
    write_config()
    create_accounts()
    craft_legacy_seals()
    patch_filemeta()
    mint_sessions()
    start_server()
    # 基础封版：Q3 正式、Q2 正式、Q2 功能（Q4 功能走 phase1/2，Q4 正式不封）
    run_phase("seal-layers")
    print("baseline ready:", BASE)


def tamper_remote(drop_a=False):
    with open(STUB_STATE, encoding="utf-8") as f:
        st = json.load(f)
    files = st["files"]
    if drop_a:
        # 重拍在途态时用：清掉 A 的远端记录，A 重新变为可上传
        for k in [k for k in files if k.startswith("example-repo/V1.2.0A/")]:
            del files[k]
    # B：3 个哈希不一致 + 2 个清单外多余（远端共 214 个）
    bkeys = sorted(k for k in files if k.startswith("example-repo/V1.2.0B/"))
    assert len(bkeys) == 212, "B remote count %d != 212" % len(bkeys)
    for k in bkeys[:3]:
        for algo in ("sha256", "sha1", "md5"):
            files[k][algo] = "0" * len(files[k][algo])
    files["example-repo/V1.2.0B/残留文件-1.bin"] = {
        "sha256": "a" * 64, "sha1": "a" * 40, "md5": "a" * 32,
        "size": int(1.2 * MIB)}
    files["example-repo/V1.2.0B/残留文件-2.bin"] = {
        "sha256": "b" * 64, "sha1": "b" * 40, "md5": "b" * 32,
        "size": int(0.8 * MIB)}
    # C：远端 37 个 = 32 一致 + 4 哈希不一致 + 1 清单外（合计约 410 MB）
    cdir = os.path.join(STORAGE, PROJ, "2026Q4", "功能版本", "V1.2.0C")
    good = ["patch-tool.exe", "data-pack.bin", "install-guide.docx",
            "release-notes.pdf"] + ["data-%03d.bin" % i for i in range(1, 29)]
    for name in good:
        files["example-repo/V1.2.0C/" + name] = file_hashes(
            os.path.join(cdir, name))
    for i in range(29, 33):
        meta = file_hashes(os.path.join(cdir, "data-%03d.bin" % i))
        for algo in ("sha256", "sha1", "md5"):
            meta[algo] = "0" * len(meta[algo])
        files["example-repo/V1.2.0C/data-%03d.bin" % i] = meta
    files["example-repo/V1.2.0C/旧版残留-请删除.txt"] = {
        "sha256": "c" * 64, "sha1": "c" * 40, "md5": "c" * 32, "size": 2048}
    with open(STUB_STATE, "w", encoding="utf-8") as f:
        json.dump(st, f, ensure_ascii=False)
    print("remote tampered: B=214, C=37")


def phase2():
    run_phase("seal-q4")          # DEMO-USER-A封版（桩仍快速，先完成封版哈希）
    tamper_remote()
    start_server(upload_delay_ms=3000)   # 慢速桩重启：上传任务长时间在途
    run_phase("start-task")       # 发起 A/B/C 任务后立即返回（不等完成）
    print("phase2 ready: task running")


def phase2b():
    """重拍在途态：解封→重封→清 A 远端→再污染 B/C→慢速桩重启→再发任务。"""
    run_phase("unseal-q4")
    run_phase("seal-q4")
    tamper_remote(drop_a=True)
    start_server(upload_delay_ms=3000)
    run_phase("start-task")
    print("phase2b ready: task running (fresh)")


def lock_zhaoliu():
    """把DEMO-USER-D置为已锁定（剩约 12 分钟）：login_by_ip 是 (IP+账号) 失败
    计数，浏览器在沙箱里没法从他的绑定 IP 发起真实失败登录，直接按
    存储格式构造，与真实锁定同一字段。"""
    import datetime
    doc = users_json()
    until = (datetime.datetime.now(datetime.timezone.utc)
             + datetime.timedelta(minutes=12)).strftime("%Y-%m-%dT%H:%M:%SZ")
    for u in doc["users"]:
        if u["name"] == "demo-user-d":
            u["login_by_ip"] = {"192.0.2.3": {"failures": 5,
                                              "locked_until": until}}
    save_users(doc)
    print("demo-user-d locked until", until)


if __name__ == "__main__":
    cmd = sys.argv[1] if len(sys.argv) > 1 else "baseline"
    if cmd == "baseline":
        baseline()
    elif cmd == "phase1":
        run_phase("seal-upload-b")   # DEMO-USER-B会话封版 + 只传 B
        run_phase("unseal-q4")       # DEMO-USER-A会话解封 → 原型未封版态
        print("phase1 ready: unsealed state")
    elif cmd == "phase2":
        phase2()
    elif cmd == "phase2b":
        phase2b()
    elif cmd == "lock-demo-user-d":
        lock_zhaoliu()
    elif cmd == "stop":
        stop_server()
    else:
        sys.exit("unknown command: " + cmd)
