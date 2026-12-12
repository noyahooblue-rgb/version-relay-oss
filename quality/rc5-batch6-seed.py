"""Seed two formal versions (rc6: only 正式版本 compare) for quality/rc5-batch6.mjs (all fictional):
a 5000-line config file changed only at line 4000.

Usage: python3 quality/rc5-batch6-seed.py <storage-root>
"""
import os
import sys

root = sys.argv[1]
layer = os.path.join(root, "DEMO-PROJ", "DEMO-BATCH6", "正式版本")
for build in ("B46.01", "B46.02"):
    d = os.path.join(layer, "DEMO-G-APP_V01.1Y_" + build)
    os.makedirs(d, exist_ok=True)
    with open(os.path.join(d, "demo-config.xml"), "w", encoding="utf-8") as f:
        for i in range(1, 5001):
            if build == "B46.02" and i == 4000:
                f.write('  <entry key="demo.key.04000" value="changed"/>\n')
            else:
                f.write('  <entry key="demo.key.%05d" value="v%d"/>\n' % (i, i))
