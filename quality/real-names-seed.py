"""造一个名字像真包的虚构版本：GBK 中文名、超长名、带空格和特殊字符的名字、几百个 jar 的 lib、上千个文件的目录。

用法：python3 quality/real-names-seed.py <存储根目录>
给 ui-consistency.mjs（名字有没有被截断）和 pkgview-names.mjs（列得全不全、点不点得开）用。
现场再发现新的样子，先加到这里和 internal/pkgview/field_test.go，再修。
"""
import io
import pathlib
import sys
import zipfile

VERSION = "DEMO-NAMES/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.09"
LONG = "demo-order-settlement-service-with-a-rather-long-artifact-name-and-qualifier-2.13.4-20261224.081500-17"


class RawName(zipfile.ZipInfo):
    """名字按给定字节写入，不带 UTF-8 标记，和 Windows 上常见压缩软件一样。"""

    def _encodeFilenameFlags(self):
        return self.filename.encode("gbk"), self.flag_bits & ~0x800


def build(entries):
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED) as z:
        for name, data in entries:
            info = RawName(name)
            info.compress_type = zipfile.ZIP_DEFLATED
            z.writestr(info, data)
    return buf.getvalue()


jar = build([(f"com/demo/C{i}.class", b"x") for i in range(200)])
app = build(
    [("META-INF/MANIFEST.MF", "Manifest-Version: 1.0\n")]
    + [(f"BOOT-INF/lib/{LONG}-{i:03d}.jar", jar) for i in range(260)]
    + [("BOOT-INF/classes/com/demo/App.class", b"x")]
)
package = build([
    ("部署说明/升级步骤（必读）.txt", "第一步".encode("gbk")),
    ("数据库脚本/01_建表 v1..v2.sql", "select 1;"),
    ("50%off&a=b#c+d.txt", "特殊字符"),
    (LONG + ".txt", "长名字"),
    ("demo-app.jar", app),
] + [(f"很多文件/{i:04d}.txt", "x") for i in range(2100)])
d = pathlib.Path(sys.argv[1]) / VERSION
d.mkdir(parents=True, exist_ok=True)
(d / "demo-package.zip").write_bytes(package)
(d / (LONG + "-部署说明与回退步骤.txt")).write_text("x", encoding="utf-8")
