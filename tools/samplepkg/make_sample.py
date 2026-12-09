#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""VersionRelay 0.9 N9-01 全虚构样本包生成器。

一条命令生成两个版本文件夹：
  DEMO-G-APP_V01.1Y_B44.10（旧） 与 DEMO-G-APP_V01.1Y_B44.01（新）

结构（规格 N9-01）：
  版本文件夹 → demo-launcher.exe → demo-service-package.zip（服务包）
  → demo-service/ 服务目录 → demo-app.jar（Spring Boot 大 jar）
  → BOOT-INF/classes 与 BOOT-INF/lib/*.jar → class 文件。

内容含：.sql、mapper XML、class 内写死 SQL、中文文件名、0 字节文件、
含空格和圆括号的文件名、GBK 与 UTF-8 两种编码文本、超过 5 层的嵌套 zip、
一个高压缩比炸弹样本（单独放在 bomb/ 下）。两版差异见 expected-diff.md。

只用 Python 标准库，无第三方依赖。沙箱无 JDK：class 文件由本脚本手工
构造最小合法 class（常量池含 SQL 字符串常量），并由脚本自带解析器回读
常量池验证。

用法：
  python3 tools/samplepkg/make_sample.py            # 生成到 tools/samplepkg/out/
  python3 tools/samplepkg/make_sample.py --out DIR  # 生成到指定目录
  python3 tools/samplepkg/make_sample.py --verify   # 确定性 + 关键属性 + 差异清单校验

确定性：zip 条目固定时间戳（1980-01-01）、固定排序、固定权限位；
重跑两次产物逐文件 sha256 完全一致（--verify 证明）。
"""

import argparse
import hashlib
import io
import os
import struct
import sys
import tempfile
import zipfile

VERSION_OLD = "DEMO-G-APP_V01.1Y_B44.10"
VERSION_NEW = "DEMO-G-APP_V01.1Y_B44.01"

ZIP_DATE = (1980, 1, 1, 0, 0, 0)  # zip 纪元，保证字节级确定性

# ---------------------------------------------------------------------------
# class 内写死的 SQL（虚构）。N9-06 的 SQL 清单功能将从常量池提取它们。
# ---------------------------------------------------------------------------
SQL_USER_OLD = "SELECT id, name, status FROM demo_user WHERE status = ?"
SQL_USER_NEW = "SELECT id, name, status FROM demo_user WHERE status = ? AND deleted = 0"
SQL_ORDER_UPDATE = "UPDATE demo_order SET amount = ? WHERE id = ?"
SQL_ORDER_QUERY = "SELECT id, amount FROM demo_order WHERE user_id = ?"
SQL_REPORT_INSERT = "INSERT INTO demo_report (user_id, total) VALUES (?, ?)"
SQL_LEGACY_DELETE = "DELETE FROM demo_legacy WHERE expired = 1"
SQL_CONFIG = "SELECT cfg_value FROM demo_config WHERE cfg_key = ?"

# ---------------------------------------------------------------------------
# 确定性 zip 写入：条目按名排序、固定时间戳与权限位。
# ---------------------------------------------------------------------------

def zip_bytes(entries):
    """entries: list[(arcname, bytes)] -> 确定性 zip 字节。"""
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, data in sorted(entries, key=lambda kv: kv[0]):
            info = zipfile.ZipInfo(name, date_time=ZIP_DATE)
            info.compress_type = zipfile.ZIP_DEFLATED
            info.create_system = 3
            info.external_attr = 0o644 << 16
            zf.writestr(info, data)
    return buf.getvalue()


# ---------------------------------------------------------------------------
# 最小合法 class 文件构造与常量池回读。
# 结构：this/super 类引用 + 一个 <init> 构造器（真实字节码：
# aload_0; invokespecial Object.<init>; return）+ 若干 CONSTANT_String。
# ---------------------------------------------------------------------------

def _u2(n):
    return struct.pack(">H", n)


def _u4(n):
    return struct.pack(">I", n)


def build_class(internal_name, string_constants):
    cp = []

    def add(entry):
        cp.append(entry)
        return len(cp)  # 常量池下标从 1 起

    def utf8(s):
        b = s.encode("utf-8")
        return add(b"\x01" + _u2(len(b)) + b)

    i_this_name = utf8(internal_name)
    i_this = add(b"\x07" + _u2(i_this_name))            # CONSTANT_Class this
    i_super_name = utf8("java/lang/Object")
    i_super = add(b"\x07" + _u2(i_super_name))          # CONSTANT_Class super
    i_init = utf8("<init>")
    i_void = utf8("()V")
    i_nt = add(b"\x0c" + _u2(i_init) + _u2(i_void))     # NameAndType
    i_mref = add(b"\x0a" + _u2(i_super) + _u2(i_nt))    # Methodref Object.<init>
    i_code = utf8("Code")
    for s in string_constants:
        i_s = utf8(s)
        add(b"\x08" + _u2(i_s))                         # CONSTANT_String

    out = io.BytesIO()
    out.write(b"\xca\xfe\xba\xbe")
    out.write(_u2(0) + _u2(52))                         # minor 0, major 52 (Java 8)
    out.write(_u2(len(cp) + 1))
    for e in cp:
        out.write(e)
    out.write(_u2(0x0021))                              # ACC_PUBLIC | ACC_SUPER
    out.write(_u2(i_this) + _u2(i_super))
    out.write(_u2(0))                                   # interfaces_count
    out.write(_u2(0))                                   # fields_count
    code = b"\x2a" + b"\xb7" + _u2(i_mref) + b"\xb1"    # aload_0; invokespecial; return
    code_attr = _u2(1) + _u2(1) + _u4(len(code)) + code + _u2(0) + _u2(0)
    out.write(_u2(1))                                   # methods_count
    out.write(_u2(0x0001) + _u2(i_init) + _u2(i_void))  # public <init>()V
    out.write(_u2(1))                                   # method attributes_count
    out.write(_u2(i_code) + _u4(len(code_attr)) + code_attr)
    out.write(_u2(0))                                   # class attributes_count
    return out.getvalue()


def parse_class_utf8(data):
    """回读 class 常量池，返回全部 CONSTANT_Utf8 字符串（校验用）。"""
    if data[:4] != b"\xca\xfe\xba\xbe":
        raise ValueError("not a class file")
    pos = 8
    cp_count = struct.unpack(">H", data[pos:pos + 2])[0]
    pos += 2
    strings = []
    i = 1
    while i < cp_count:
        tag = data[pos]
        pos += 1
        if tag == 1:  # Utf8
            ln = struct.unpack(">H", data[pos:pos + 2])[0]
            pos += 2
            strings.append(data[pos:pos + ln].decode("utf-8", "replace"))
            pos += ln
        elif tag in (7, 8, 16, 19, 20):  # Class, String, MethodType, Module, Package
            pos += 2
        elif tag in (9, 10, 11, 12, 17, 18):  # refs, NameAndType, Dynamic, InvokeDynamic
            pos += 4
        elif tag in (3, 4):  # Integer, Float
            pos += 4
        elif tag in (5, 6):  # Long, Double（占两个下标）
            pos += 8
            i += 1
        elif tag == 15:  # MethodHandle
            pos += 3
        else:
            raise ValueError("unknown constant pool tag %d" % tag)
        i += 1
    return strings


# ---------------------------------------------------------------------------
# 文本素材（全部虚构）
# ---------------------------------------------------------------------------

SCHEMA_SQL = """-- DEMO-G-APP demo schema (fictional)
CREATE TABLE demo_user (
  id BIGINT PRIMARY KEY,
  name VARCHAR(64),
  status VARCHAR(16),
  deleted INT DEFAULT 0
);
CREATE TABLE demo_order (
  id BIGINT PRIMARY KEY,
  user_id BIGINT,
  amount DECIMAL(12,2)
);
"""

UPGRADE_SQL_OLD = """-- upgrade script shipped with B44.10 (fictional)
ALTER TABLE demo_user ADD COLUMN email VARCHAR(64);
"""

UPGRADE_SQL_NEW = """-- upgrade script shipped with B44.01 (fictional)
ALTER TABLE demo_user ADD COLUMN email VARCHAR(128);
ALTER TABLE demo_order ADD COLUMN currency VARCHAR(8) DEFAULT 'CNY';
"""

PATCH_SQL_NEW = """-- patch added in B44.01 (fictional)
ALTER TABLE demo_order ADD COLUMN remark VARCHAR(255);
"""

USER_MAPPER_XML = """<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.app.mapper.UserMapper">
  <select id="findByStatus" resultType="map">
    SELECT id, name FROM demo_user WHERE status = #{status}
  </select>
</mapper>
"""

REPORT_MAPPER_XML = """<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.app.mapper.ReportMapper">
  <insert id="addReport">
    INSERT INTO demo_report (user_id, total) VALUES (#{userId}, #{total})
  </insert>
</mapper>
"""

APP_YML_OLD = """spring:
  application:
    name: demo-app
demo:
  timeout-seconds: 30
  feature-flag: true
"""

APP_YML_NEW = """spring:
  application:
    name: demo-app
demo:
  timeout-seconds: 45
  feature-flag: true
"""

README_OLD = "DEMO-G-APP 演示包（全虚构样本）\n版本：B44.10\n本包不含任何真实信息。\n"
README_NEW = "DEMO-G-APP 演示包（全虚构样本）\n版本：B44.01\n本包不含任何真实信息。\n变更：见 tools/samplepkg/expected-diff.md。\n"

# GBK 编码文本（中文文件名 + GBK 内容，双重要求各占一份）
GBK_SHUOMING = "演示服务说明\n本文件以 GBK 编码保存，用于验证中文文件名与编码识别。\n".encode("gbk")
GBK_LEGACY = "历史备注（GBK 编码）\n旧版部署注意事项：演示内容，无真实信息。\n".encode("gbk")

RELEASE_NOTES_TXT = (
    "Release notes (demo, fictional)\n"
    "This file name contains spaces and parentheses on purpose.\n"
)
OLD_NOTES_TXT = "old notes - removed in B44.01 (demo)\n"
NEW_FEATURE_TXT = "新功能说明（全虚构）\nB44.01 新增报表功能演示，无真实信息。\n"

APP_PROPERTIES = "spring.application.name=demo-app\ndemo.build=demo\n"

FAT_MANIFEST = (
    "Manifest-Version: 1.0\r\n"
    "Main-Class: org.springframework.boot.loader.JarLauncher\r\n"
    "Start-Class: com.demo.app.DemoApplication\r\n"
    "Spring-Boot-Version: 3.3.0-demo\r\n"
    "\r\n"
)
LIB_MANIFEST = "Manifest-Version: 1.0\n\n"


def fake_exe_bytes():
    """虚构 exe 字节：MZ 头 + 确定性填充。"""
    body = bytes(((i * 37 + 11) % 256) for i in range(4096))
    return b"MZ" + b"DEMO-EXE-FICTIONAL\x00" + body


def nested_deep_zip():
    """超过 5 层的嵌套：nested-deep.zip → level2 → … → level6 → payload.txt。"""
    data = zip_bytes([("payload.txt", b"deep payload: innermost layer reached (demo)\n")])
    for level in (6, 5, 4, 3, 2):
        data = zip_bytes([("level%d.zip" % level, data)])
    return data  # 最外层即 nested-deep.zip 的内容


def bomb_zip():
    """高压缩比炸弹样本：16 MiB 全零数据，deflate 后约万分之一。"""
    return zip_bytes([("bomb-payload.bin", b"\x00" * (16 * 1024 * 1024))])


def lib_jar(class_name, strings):
    return zip_bytes([
        ("META-INF/MANIFEST.MF", LIB_MANIFEST.encode("utf-8")),
        (class_name.replace(".", "/") + ".class", build_class(class_name, strings)),
    ])


def fat_jar_bytes(new):
    """Spring Boot 大 jar：BOOT-INF/classes + BOOT-INF/lib/*.jar。"""
    classes = [
        ("BOOT-INF/classes/com/demo/app/DemoApplication.class",
         build_class("com.demo.app.DemoApplication", ["demo-app"])),
        ("BOOT-INF/classes/com/demo/app/UserService.class",
         build_class("com.demo.app.UserService", [SQL_USER_NEW if new else SQL_USER_OLD])),
        ("BOOT-INF/classes/com/demo/app/OrderService.class",
         build_class("com.demo.app.OrderService", [SQL_ORDER_UPDATE, SQL_ORDER_QUERY])),
        ("BOOT-INF/classes/application.properties", APP_PROPERTIES.encode("utf-8")),
        ("BOOT-INF/classes/mapper/UserMapper.xml", USER_MAPPER_XML.encode("utf-8")),
    ]
    if new:
        classes.append(("BOOT-INF/classes/com/demo/app/ReportService.class",
                        build_class("com.demo.app.ReportService", [SQL_REPORT_INSERT])))
        classes.append(("BOOT-INF/classes/mapper/ReportMapper.xml",
                        REPORT_MAPPER_XML.encode("utf-8")))
    else:
        classes.append(("BOOT-INF/classes/com/demo/app/LegacyHelper.class",
                        build_class("com.demo.app.LegacyHelper", [SQL_LEGACY_DELETE])))

    libs = [
        ("BOOT-INF/lib/demo-core-1.0.jar",
         lib_jar("com.demo.core.DemoCore", [SQL_CONFIG])),
        ("BOOT-INF/lib/demo-util-1.0.jar",
         lib_jar("com.demo.util.TextUtil", ["DEMO-TEXT-V2" if new else "DEMO-TEXT-V1"])),
        ("BOOT-INF/lib/thirdparty-json-%s.jar" % ("2.2" if new else "2.1"),
         lib_jar("com.thirdparty.json.JsonTool", ["json-lib 2.2" if new else "json-lib 2.1"])),
    ]
    return zip_bytes([("META-INF/MANIFEST.MF", FAT_MANIFEST.encode("utf-8"))] + classes + libs)


def service_zip_bytes(new):
    """服务包 zip：服务目录 demo-service/ 下放 jar、配置、SQL、文档等。"""
    entries = [
        ("demo-service/demo-app.jar", fat_jar_bytes(new)),
        ("demo-service/config/application.yml", (APP_YML_NEW if new else APP_YML_OLD).encode("utf-8")),
        ("demo-service/config/说明.txt", GBK_SHUOMING),
        ("demo-service/config/legacy-notes.txt", GBK_LEGACY),
        ("demo-service/db/schema.sql", SCHEMA_SQL.encode("utf-8")),
        ("demo-service/db/upgrade.sql", (UPGRADE_SQL_NEW if new else UPGRADE_SQL_OLD).encode("utf-8")),
        ("demo-service/docs/release notes (v1).txt", RELEASE_NOTES_TXT.encode("utf-8")),
        ("demo-service/logs/empty.log", b""),
        ("demo-service/nested/nested-deep.zip", nested_deep_zip()),
    ]
    if new:
        entries.append(("demo-service/db/patch-1.1.sql", PATCH_SQL_NEW.encode("utf-8")))
        entries.append(("demo-service/docs/新功能说明.txt", NEW_FEATURE_TXT.encode("utf-8")))
    else:
        entries.append(("demo-service/docs/old-notes.txt", OLD_NOTES_TXT.encode("utf-8")))
    return zip_bytes(entries)


def build_version(new):
    """返回 {相对路径: 字节} —— 一个版本文件夹的全部顶层文件。"""
    return {
        "demo-launcher.exe": fake_exe_bytes(),
        "readme.txt": (README_NEW if new else README_OLD).encode("utf-8"),
        "demo-service-package.zip": service_zip_bytes(new),
        "bomb/bomb-high-ratio.zip": bomb_zip(),
    }


def build_all(outdir):
    os.makedirs(outdir, exist_ok=True)
    written = []
    for version, new in ((VERSION_OLD, False), (VERSION_NEW, True)):
        for rel, data in sorted(build_version(new).items()):
            path = os.path.join(outdir, version, *rel.split("/"))
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "wb") as f:
                f.write(data)
            written.append(path)
    return written


# ---------------------------------------------------------------------------
# 校验：哈希树、递归包内清单、差异计算、与 expected-diff.md 对照
# ---------------------------------------------------------------------------

def tree_hashes(root):
    """{相对路径: sha256} —— root 下全部普通文件。"""
    out = {}
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames.sort()
        for fn in sorted(filenames):
            full = os.path.join(dirpath, fn)
            rel = os.path.relpath(full, root).replace(os.sep, "/")
            with open(full, "rb") as f:
                out[rel] = hashlib.sha256(f.read()).hexdigest()
    return out


def _add_archive_entries(out, prefix, data):
    try:
        zf = zipfile.ZipFile(io.BytesIO(data))
    except zipfile.BadZipFile:
        return
    for info in zf.infolist():
        if info.is_dir():
            continue
        content = zf.read(info.filename)
        path = prefix + "!/" + info.filename
        out[path] = hashlib.sha256(content).hexdigest()
        if info.filename.lower().endswith((".zip", ".jar")):
            _add_archive_entries(out, path, content)


def recursive_map(version_dir):
    """{路径: sha256} —— 顶层文件 + 递归展开 zip/jar 的包内路径（!/ 连接）。"""
    out = {}
    for rel, digest in tree_hashes(version_dir).items():
        out[rel] = digest
        if rel.lower().endswith((".zip", ".jar")):
            with open(os.path.join(version_dir, *rel.split("/")), "rb") as f:
                _add_archive_entries(out, rel, f.read())
    return out


def compute_diff(old_map, new_map):
    added = sorted(set(new_map) - set(old_map))
    deleted = sorted(set(old_map) - set(new_map))
    modified = sorted(p for p in set(old_map) & set(new_map) if old_map[p] != new_map[p])
    return added, deleted, modified


def parse_expected_diff(md_path):
    """从 expected-diff.md 读三节清单：行首 '- `' 反引号内的路径。"""
    sections = {"新增": [], "删除": [], "修改": []}
    current = None
    with open(md_path, encoding="utf-8") as f:
        for line in f:
            line = line.rstrip("\n")
            if line.startswith("## "):
                current = None
                for key in sections:
                    if key in line:
                        current = key
                        break
                continue
            if current and line.startswith("- `"):
                end = line.find("`", 3)
                if end > 3:
                    sections[current].append(line[3:end])
    return sections["新增"], sections["删除"], sections["修改"]


def nested_chain_depth(zip_data):
    """沿第一条 .zip 条目向下数归档层数（含自身）。"""
    depth = 0
    data = zip_data
    while True:
        try:
            zf = zipfile.ZipFile(io.BytesIO(data))
        except zipfile.BadZipFile:
            return depth
        depth += 1
        inner = [n for n in zf.namelist() if n.lower().endswith(".zip")]
        if not inner:
            return depth
        data = zf.read(inner[0])


def find_class_bytes(version_dir, suffix):
    """在服务包 → fat jar 里按路径后缀找 class 字节。"""
    svc = zipfile.ZipFile(os.path.join(version_dir, "demo-service-package.zip"))
    jar = zipfile.ZipFile(io.BytesIO(svc.read("demo-service/demo-app.jar")))
    for name in jar.namelist():
        if name.endswith(suffix):
            return jar.read(name)
    raise KeyError(suffix)


def verify():
    failures = []

    def check(label, ok, detail=""):
        print("[%s] %s%s" % ("OK " if ok else "FAIL", label, (" — " + detail) if detail else ""))
        if not ok:
            failures.append(label)

    script_dir = os.path.dirname(os.path.abspath(__file__))
    md_path = os.path.join(script_dir, "expected-diff.md")

    with tempfile.TemporaryDirectory() as t1, tempfile.TemporaryDirectory() as t2:
        build_all(t1)
        build_all(t2)

        # 1) 确定性：两次生成逐文件 sha256 完全一致
        h1, h2 = tree_hashes(t1), tree_hashes(t2)
        check("确定性：两次生成哈希一致", h1 == h2, "%d 个顶层文件" % len(h1))

        old_dir = os.path.join(t1, VERSION_OLD)
        new_dir = os.path.join(t1, VERSION_NEW)

        # 2) class 常量池回读：两版 UserService 的 SQL 与差异点
        old_sql = parse_class_utf8(find_class_bytes(old_dir, "com/demo/app/UserService.class"))
        new_sql = parse_class_utf8(find_class_bytes(new_dir, "com/demo/app/UserService.class"))
        check("class 常量池：旧版 UserService 含原 SQL", SQL_USER_OLD in old_sql)
        check("class 常量池：新版 UserService 含改后 SQL", SQL_USER_NEW in new_sql)
        check("class 常量池：新版不含旧 SQL", SQL_USER_OLD not in new_sql)
        core = parse_class_utf8(_read_lib_class(old_dir))
        check("class 常量池：demo-core 内含配置 SQL", SQL_CONFIG in core)

        # 3) 嵌套层数 > 5
        svc = zipfile.ZipFile(os.path.join(old_dir, "demo-service-package.zip"))
        depth = nested_chain_depth(svc.read("demo-service/nested/nested-deep.zip"))
        check("嵌套层数 > 5", depth > 5, "实测 %d 层（不含服务包本身）" % depth)

        # 4) 炸弹样本压缩比
        bomb = zipfile.ZipFile(os.path.join(old_dir, "bomb", "bomb-high-ratio.zip"))
        info = bomb.infolist()[0]
        ratio = info.file_size / max(1, info.compress_size)
        check("炸弹样本高压缩比", ratio >= 100,
              "解压 %d 字节 / 压缩 %d 字节 ≈ %.0f:1" % (info.file_size, info.compress_size, ratio))

        # 5) 必备内容：0 字节、GBK、中文名、空格括号名
        names = svc.namelist()
        empty = svc.getinfo("demo-service/logs/empty.log")
        check("0 字节文件存在", empty.file_size == 0)
        gbk_text = svc.read("demo-service/config/说明.txt").decode("gbk")
        check("GBK 文本可按 GBK 解码", "GBK" in gbk_text)
        check("中文文件名存在", "demo-service/docs/新功能说明.txt"
              in zipfile.ZipFile(os.path.join(new_dir, "demo-service-package.zip")).namelist())
        check("空格+括号文件名存在", "demo-service/docs/release notes (v1).txt" in names)

        # 6) 实测差异 == expected-diff.md
        added, deleted, modified = compute_diff(recursive_map(old_dir), recursive_map(new_dir))
        exp_added, exp_deleted, exp_modified = parse_expected_diff(md_path)
        check("差异清单：新增一致", added == sorted(exp_added),
              "实测 %d 项 / 清单 %d 项" % (len(added), len(exp_added)))
        check("差异清单：删除一致", deleted == sorted(exp_deleted),
              "实测 %d 项 / 清单 %d 项" % (len(deleted), len(exp_deleted)))
        check("差异清单：修改一致", modified == sorted(exp_modified),
              "实测 %d 项 / 清单 %d 项" % (len(modified), len(exp_modified)))
        if added != sorted(exp_added):
            print("  新增差异：实测多 %s；清单多 %s" % (
                sorted(set(added) - set(exp_added)), sorted(set(exp_added) - set(added))))
        if deleted != sorted(exp_deleted):
            print("  删除差异：实测多 %s；清单多 %s" % (
                sorted(set(deleted) - set(exp_deleted)), sorted(set(exp_deleted) - set(deleted))))
        if modified != sorted(exp_modified):
            print("  修改差异：实测多 %s；清单多 %s" % (
                sorted(set(modified) - set(exp_modified)), sorted(set(exp_modified) - set(modified))))

    print("校验结论：%s" % ("全部通过" if not failures else "失败 %d 项：%s" % (len(failures), failures)))
    return 1 if failures else 0


def _read_lib_class(version_dir):
    """从 fat jar 的 BOOT-INF/lib/demo-core-1.0.jar 里取 DemoCore.class 字节。"""
    svc = zipfile.ZipFile(os.path.join(version_dir, "demo-service-package.zip"))
    jar = zipfile.ZipFile(io.BytesIO(svc.read("demo-service/demo-app.jar")))
    core = zipfile.ZipFile(io.BytesIO(jar.read("BOOT-INF/lib/demo-core-1.0.jar")))
    return core.read("com/demo/core/DemoCore.class")


def main(argv=None):
    # Windows consoles/runners may default stdout to a legacy code page;
    # Chinese progress lines must not crash generation (revision,
    # windows-ci: UnicodeEncodeError on cp1252 stdout).
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.reconfigure(encoding="utf-8", errors="replace")
        except (AttributeError, ValueError):
            pass
    parser = argparse.ArgumentParser(description="VersionRelay N9-01 全虚构样本包生成器")
    parser.add_argument("--out", default=os.path.join(os.path.dirname(os.path.abspath(__file__)), "out"),
                        help="输出目录（默认 tools/samplepkg/out）")
    parser.add_argument("--verify", action="store_true",
                        help="校验模式：确定性、class 常量池、嵌套层数、炸弹压缩比、差异清单")
    args = parser.parse_args(argv)

    if args.verify:
        return verify()

    written = build_all(args.out)
    for version in (VERSION_OLD, VERSION_NEW):
        vdir = os.path.join(args.out, version)
        hashes = tree_hashes(vdir)
        print("%s：" % version)
        for rel in sorted(hashes):
            print("  %s  sha256=%s" % (rel, hashes[rel]))
    print("共生成 %d 个文件 → %s" % (len(written), args.out))
    return 0


if __name__ == "__main__":
    sys.exit(main())
