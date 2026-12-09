# N9-01 样本包已知差异清单

基准：`DEMO-G-APP_V01.1Y_B44.10`（旧）→ `DEMO-G-APP_V01.1Y_B44.01`（新）。

路径口径：相对版本文件夹；包内路径用 `!/` 连接归档层级，例如
`demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/classes/...`。
容器文件（服务包 zip、fat jar）因内含文件变化、自身字节随之变化，列入「修改」并注明。
本清单是 N9-05 文件级比对的期望值；`make_sample.py --verify` 会实测差异并与本清单逐项对照。

## 新增（7 项）

- `demo-service-package.zip!/demo-service/db/patch-1.1.sql` — 新增 .sql 文件
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/classes/com/demo/app/ReportService.class` — 新增 class，含 INSERT SQL 常量
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/classes/mapper/ReportMapper.xml` — 新增 mapper XML
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.2.jar` — 第三方 jar 升版（2.1 → 2.2）
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.2.jar!/META-INF/MANIFEST.MF` — 随升版 jar 出现的内部条目
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.2.jar!/com/thirdparty/json/JsonTool.class` — 随升版 jar 出现的内部条目
- `demo-service-package.zip!/demo-service/docs/新功能说明.txt` — 新增中文文件名 UTF-8 文本

## 删除（5 项）

- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/classes/com/demo/app/LegacyHelper.class` — 删除 class，原含 DELETE SQL 常量
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.1.jar` — 第三方 jar 旧版
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.1.jar!/META-INF/MANIFEST.MF` — 随旧版 jar 消失的内部条目
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/thirdparty-json-2.1.jar!/com/thirdparty/json/JsonTool.class` — 随旧版 jar 消失的内部条目
- `demo-service-package.zip!/demo-service/docs/old-notes.txt` — 删除旧说明文件

## 修改（8 项）

- `demo-service-package.zip` — 容器：因内含文件变化
- `demo-service-package.zip!/demo-service/config/application.yml` — 配置值变化（timeout-seconds 30 → 45）
- `demo-service-package.zip!/demo-service/db/upgrade.sql` — .sql 变化（email 列宽 64 → 128，新增 currency 语句）
- `demo-service-package.zip!/demo-service/demo-app.jar` — 容器：因内含文件变化
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/classes/com/demo/app/UserService.class` — class 内 SQL 变化（WHERE 子句新增 AND deleted = 0）
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/demo-util-1.0.jar` — 自研 lib jar：因内含 class 变化
- `demo-service-package.zip!/demo-service/demo-app.jar!/BOOT-INF/lib/demo-util-1.0.jar!/com/demo/util/TextUtil.class` — class 字符串常量变化（DEMO-TEXT-V1 → V2）
- `readme.txt` — 版本说明文本变化

合计：新增 7、删除 5、修改 8，共 20 项（递归展开到最内层条目）。其余文件（demo-launcher.exe、bomb 炸弹样本、
嵌套 zip、schema.sql、GBK 文本、0 字节文件、空格括号名文件、UserMapper.xml、
OrderService.class、DemoApplication.class、demo-core-1.0.jar 等）两版完全一致，不在清单内。
