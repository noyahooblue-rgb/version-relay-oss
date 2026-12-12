"""Seed two formal versions (rc6: only 正式版本 compare) for quality/rc5-batch4.mjs (all fictional).

Usage: python3 quality/rc5-batch4-seed.py <storage-root>
"""
import os
import sys
import zipfile

MAPPER = """<?xml version="1.0" encoding="UTF-8"?>
<mapper namespace="com.demo.sql.OrderMapper">
  <sql id="cols">id, total{extra}</sql>
  <select id="q1">SELECT <include refid="cols"/> FROM demo_order WHERE id = #{{id}}</select>
  <select id="q2">SELECT id FROM demo_order <where><if test="{cond}">AND status = #{{status}}</if></where></select>
  <update id="mk">CREATE TABLE demo_tmp (id INT{ddl})</update>
</mapper>
"""

root = sys.argv[1]
layer = os.path.join(root, "DEMO-PROJ", "DEMO-BATCH4", "正式版本")
for build, extra, cond, ddl in (("B44.01", "", "status != null", ""), ("B44.02", ", currency", "status != null and status != ''", ", v INT")):
    d = os.path.join(layer, "DEMO-G-APP_V01.1Y_" + build)
    os.makedirs(d, exist_ok=True)
    with zipfile.ZipFile(os.path.join(d, "demo-sql-1.0.jar"), "w") as z:
        z.writestr("mapper/OrderMapper.xml", MAPPER.format(extra=extra, cond=cond, ddl=ddl))
