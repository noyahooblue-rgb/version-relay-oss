"""给使用手册截图造虚构数据（全部为示例，不含任何真实项目、地址或人名）。

用法: python3 docs/manual/tools/seed.py <存储根> <本地待上传目录> <JFrog 桩状态文件>
"""
import hashlib
import io
import json
import os
import random
import sys
import zipfile

root, local, state = sys.argv[1:4]
rnd = random.Random(20261222)
FIXED = (2026, 12, 1, 9, 0, 0)


def jar(path, entries):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
        for name, body in entries.items():
            z.writestr(zipfile.ZipInfo(name, FIXED), body)


def blob(path, kb):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        f.write(rnd.randbytes(kb * 1024))


def text(path, body):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(body)


def mapper(new):
    limit = " AND STATUS = 'A'" if new else ""
    extra = '  <update id="closeOrder">UPDATE DEMO_ORDER SET STATUS = \'C\' WHERE ORDER_ID = #{id}</update>\n' if new else ""
    return ('<?xml version="1.0" encoding="UTF-8"?>\n<mapper namespace="com.demo.OrderMapper">\n'
            '  <select id="findOrder">SELECT ORDER_ID, AMOUNT FROM DEMO_ORDER WHERE ORDER_ID = #{id}' + limit + '</select>\n'
            + extra + '</mapper>\n')


def app(path, new, sub):
    entries = {
        "com/demo/" + sub + "/App.class": b"\xca\xfe\xba\xbe" + (b"new" if new else b"old"),
        "com/demo/" + sub + "/OrderService.class": b"\xca\xfe\xba\xbeorder",
        "mapper/OrderMapper.xml": mapper(new),
        "config/application.properties": "demo.timeout=%d\ndemo.name=%s\n" % (60 if new else 30, sub),
        "META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n",
    }
    if new:
        entries["com/demo/" + sub + "/RefundService.class"] = b"\xca\xfe\xba\xberefund"
    else:
        entries["com/demo/" + sub + "/LegacyService.class"] = b"\xca\xfe\xba\xbelegacy"
    jar(path, entries)


def package(modules):
    """执行码：每个部署模块一个文件夹，里面是它的 jar，jar 的 lib 里是依赖。"""
    def pack(entries):
        buf = io.BytesIO()
        with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as z:
            for n, body in entries.items():
                z.writestr(zipfile.ZipInfo(n, FIXED), body)
        return buf.getvalue()

    out = {"说明.txt": "示例\n"}
    for mod, (rate, common) in modules.items():
        out["%s/%s.jar" % (mod, mod)] = pack({
            "BOOT-INF/classes/application.yml": "demo:\n  module: %s\n  rate: %s\n" % (mod, rate),
            "BOOT-INF/lib/demo-common-1.0.jar": pack({"common.properties": "common.limit=%d\n" % common}),
            "BOOT-INF/lib/demo-util-1.0.jar": pack({"util.properties": "util.size=1\n"}),
            "BOOT-INF/lib/thirdparty-json-2.1.jar": pack({"json.txt": "json"}),
            "BOOT-INF/lib/thirdparty-pool-5.0.jar": pack({"pool.txt": "pool"}),
        })
    return out


def version(layer, name, new, sub, kb):
    d = os.path.join(root, layer, name)
    formal = layer.endswith("正式版本")
    app(os.path.join(d, "app", "demo-gateway.jar") if formal else os.path.join(d, "lib", "demo-core.jar"), new, sub)
    if formal:
        jar(os.path.join(d, "exe", "tsf_%s.zip" % name), package(
            {"demo-order": (2, 20), "demo-pay": (2, 20), "demo-notice": (1, 20)} if new else
            {"demo-order": (1, 10), "demo-pay": (1, 10), "demo-report": (1, 10), "demo-user": (1, 10)}))
    blob(os.path.join(d, "demo-app.zip"), kb)
    text(os.path.join(d, "发布说明.txt"), "示例发布说明\n1. 演示用，内容为虚构。\n")


for sub in ("1M", "1O", "1Y"):
    version("示例网银/P2612/正式版本", "DEMO-G-IFS_V01.%s_B52" % sub, False, sub, 2600)
    version("示例网银/P2701/正式版本", "DEMO-G-IFS_V01.%s_B53" % sub, True, sub, 2900)
for n, sub in enumerate(("1M", "1O", "1Y")):
    for b in (2, 3, 4):
        version("示例网银/P2701/功能版本", "DEMO-G-IFS_V01.%s_B53.%02d" % (sub, b), b > 2, sub, 900 + 300 * n + 50 * b)
version("示例手机银行/P2701/正式版本", "DEMO-M-APP_V02.1Y_B41", True, "mobile", 1800)
version("示例手机银行/P2701/功能版本", "DEMO-M-APP_V02.1Y_B41.01", True, "mobile", 1700)
version("示例柜面/P2612/正式版本", "DEMO-T-APP_V03.1Y_B30", False, "teller", 1500)

# 上传演示用的本地文件夹
for b in ("DEMO-T-APP_V03.1Y_B31.01", "DEMO-T-APP_V03.1M_B31.01"):
    d = os.path.join(local, b)
    app(os.path.join(d, "lib", "demo-core.jar"), True, "teller")
    blob(os.path.join(d, "demo-app.zip"), 1200)
    text(os.path.join(d, "发布说明.txt"), "示例发布说明\n")
os.makedirs(os.path.join(root, "示例柜面/P2701/功能版本"), exist_ok=True)
text(os.path.join(local, "操作指引.txt"), "示例文件\n")
blob(os.path.join(local, "示例工具包.zip"), 700)

# 让一个版本文件夹在“远端”已有不同内容，用来演示“需先清理远端”
other = hashlib.sha256(b"someone else").hexdigest()
with open(state, "w", encoding="utf-8") as f:
    json.dump({"files": {"DEMO-REPO/DEMO-G-IFS_V01.1Y_B53/demo-app.zip": other}}, f)
