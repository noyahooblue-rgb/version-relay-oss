"""Seed 正式版本 the way they are shipped, for quality/compare.mjs (all fictional).

Three batches, three sub-versions: SP32 (4 modules), PTF30 (1 module, a fix),
SP33 (3 modules; one of them lost the fix of PTF30).
exe/tsf_<version>.zip -> a folder per module -> its jar -> BOOT-INF.

Usage: python3 quality/compare-seed.py <storage-root>
"""
import io
import os
import sys
import zipfile


def pack(files):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w") as z:
        for name in sorted(files):
            z.writestr(zipfile.ZipInfo(name), files[name])
    return buf.getvalue()


MAPPER = """<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.%s.OrderMapper">
  <select id="findOrder">SELECT id, total%s FROM demo_order WHERE id = #{id}</select>
</mapper>
"""


def module(name, rev, core, extra=None, sql="", libs=None):
    files = {
        "META-INF/MANIFEST.MF": "Built-For: %s\n" % rev,
        "BOOT-INF/classes/application.yml": "demo:\n  name: %s\n  timeout: 30\n" % name,
        "BOOT-INF/classes/mapper/OrderMapper.xml": MAPPER % (name.replace("-", "."), sql),
        "BOOT-INF/lib/demo-core-1.0.jar": pack({"core.properties": core}),
        "BOOT-INF/lib/thirdparty-json-2.1.jar": pack({"a.txt": "json"}),
    }
    for n in range(12):
        files["BOOT-INF/lib/thirdparty-part-%02d-1.0.jar" % n] = pack({"a.txt": str(n)})
    files.update({"BOOT-INF/classes/" + k: v for k, v in (extra or {}).items()})
    files.update({"BOOT-INF/lib/" + k: v for k, v in (libs or {}).items()})
    return pack(files)


OLD, NEW = "core.limit=10\n", "core.limit=20\n"
FIX0, FIX1 = "pay.retry=1\npay.round=down\n", "pay.retry=1\npay.round=half-up\n"


def release(root, batch, build, letter, modules, scripts, timeout):
    ver = "DEMO-G-APP_V01.1%s_%s" % (letter, build)
    d = os.path.join(root, "DEMO-PROJ", batch, "正式版本", ver)
    os.makedirs(os.path.join(d, "exe", "config"), exist_ok=True)
    files = {"%s/%s-%s.jar" % (m, m, build): data for m, data in modules.items()}
    files["说明.txt"] = "demo"
    with open(os.path.join(d, "exe", "tsf_%s.zip" % ver), "wb") as f:
        f.write(pack(files))
    if letter == "Y":
        os.makedirs(os.path.join(d, "exe", "script"), exist_ok=True)
        with open(os.path.join(d, "exe", "script", "database-demo.zip"), "wb") as f:
            f.write(pack(scripts))
    with open(os.path.join(d, "exe", "config", "demo-app.yml"), "w", encoding="utf-8") as f:
        f.write("server:\n  port: 8080\n  timeout: %d\n" % timeout)


root = sys.argv[1]
for x in "YOM":
    release(root, "P2612", "SP32", x, {
        "demo-order": module("demo-order", "SP32", OLD),
        "demo-pay": module("demo-pay", "SP32", OLD, {"pay.properties": FIX0}),
        "demo-report": module("demo-report", "SP32", OLD),
        "demo-user": module("demo-user", "SP32", OLD),
    }, {"001-create.sql": "CREATE TABLE demo_order (id INT);\n"}, 30)
release(root, "20261228", "PTF30", "Y", {
    "demo-pay": module("demo-pay", "PTF30", OLD, {"pay.properties": FIX1}),
}, {"002-fix.sql": "UPDATE demo_pay SET done = 1;\n"}, 30)
for x in "YOM":
    release(root, "P2701", "SP33", x, {
        "demo-order": module("demo-order", "SP33", NEW, {"order-new.properties": "a=1\n"}, ", currency",
                             {"thirdparty-xml-3.0.jar": pack({"a.txt": "xml"})}),
        "demo-pay": module("demo-pay", "SP33", NEW, {"pay.properties": FIX0}),
        "demo-notice": module("demo-notice", "SP33", NEW),
    }, {"002-fix.sql": "UPDATE demo_pay SET done = 1;\n", "003-add.sql": "ALTER TABLE demo_order ADD currency INT;\n"}, 60)
