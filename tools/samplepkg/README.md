# N9-01 全虚构样本包

`make_sample.py` 是 VersionRelay 0.9 的全虚构样本包生成器（规格编号
N9-01）：一条命令生成两个版本文件夹
`DEMO-G-APP_V01.1Y_B44.10` 与 `DEMO-G-APP_V01.1Y_B44.01`，结构为
版本文件夹 → exe → zip 服务包 → 服务目录 → Spring Boot 大 jar
（`BOOT-INF/classes` + `BOOT-INF/lib/*.jar`）→ class 文件；内容含
.sql、mapper XML、class 内写死 SQL、中文文件名、0 字节文件、
含空格和圆括号的文件名、GBK 与 UTF-8 文本、超过 5 层的嵌套 zip、
以及单独放在 `bomb/` 下的高压缩比炸弹样本。两版之间的受控差异
（新增/删除/修改，含一处 class 内 SQL 变化与一处 .sql 变化）逐项
记录在 `expected-diff.md`，作为后续比对功能的期望值。全部内容为
虚构，不含真实 IP、人名、公司系统名；只用 Python 标准库，class
文件由脚本手工构造最小合法 class 并自带常量池回读验证。

生成与校验：

```bash
python3 tools/samplepkg/make_sample.py            # 生成到 tools/samplepkg/out/
python3 tools/samplepkg/make_sample.py --out DIR  # 生成到指定目录
python3 tools/samplepkg/make_sample.py --verify   # 校验：重跑两次逐文件 sha256 一致、
                                                  # class 常量池 SQL、嵌套层数、炸弹压缩比、
                                                  # 实测差异与 expected-diff.md 逐项一致
```
