# VersionRelay（版本中转站）

Go 单 exe，部署在 Windows；上传者登录、下载者免登录；只往 JFrog 上传，从不远程删除。
本仓是公开仓，只放虚构样例。真实配置只在部署机本地（config.yaml 被 .gitignore 忽略，凭据用 DPAPI）。

## 做完的标准

- `bash scripts/check.sh` 全绿，再开 PR。它把 CI 里能在本机跑的检查串成一条命令。
- 不过就读输出自己修，最多 3 次。第 4 次还红就停下，说清卡在哪。
- 改到的部分跑对应测试一次，最后跑一次 check.sh；单里没要求就不做基准、不重跑已通过的。
- 检查本身有错、或连不上依赖时，不要改测试、跳检查或换个写法绕过去，直接说出来。原因：检查是用户和 Atlas 判断能否合入的唯一依据。
- 修现场 bug：先写一个旧代码红、新代码绿的测试，再修。
- 写设计时逐项过一遍 docs/真实使用清单.md（名字、数量、大小、编码、上限）；现场发现新的样子，先加进清单和仿真包再修。
- 审查按 REVIEW.md 的风险分档走。作者不审自己的代码，也不自己合 PR。
- 其他成员的意见按证据判断；没有证据的反对，在单上写明并问 Claude，不要直接照做或停下。

## 铁规矩和原因

- 不写任何删除 JFrog 内容的代码路径。JFrog 是生产制品库，误删无法恢复；有问题的版本由人手工处理。只有 `internal/jfrog` 能调用 jfrog CLI 或访问 Artifactory，CI 的 B7 门禁（`TestB7|TestGate`）会拦。
- 不提交真实 IP、账号、凭据、人名、公司系统名，也不提交截图水印上的信息。仓库公开，`tools/gate.py` 和 pre-commit 会拦一部分，拦不住的靠你。样例一律用 RFC 5737 文档段地址和 DEMO- 前缀。
- 提交身份必须是 GitHub noreply 邮箱（`tools/check_identity.py` 会拦）。
- `acceptance/` 是受保护的验收测试，执行人不得修改（CI 校验 SHA256SUMS）。

## 常用命令

- 全部检查：`bash scripts/check.sh`（`CHECK_QUICK=1` 跳过全量 go test，只用于中途自查）
- 构建：`CGO_ENABLED=0 go build -trimpath -o /tmp/version-relay .`
- 单包测试：`go test -count=1 ./internal/<包名>/`
- 前端（新页面，TypeScript + Preact）：源码在 `web/src`，`npm ci` 后 `npm run build` 生成 `web/static/dist`（产物随仓提交，部署机和 go build 不需要 Node）；改了 web/src 必须重新构建再提交，check.sh 会比对产物与源码
- 起服务并在浏览器里看：见 `.claude/skills/verify/SKILL.md`
- 提交前钩子：`git config core.hooksPath .githooks`

## 代码里看不出的事

- 现场部署机是办公网 Windows PC，装的是老版 jfrog CLI v1（命令 `jfrog rt`）。给用户的命令写 cmd 写法。
- Linux 上跑不到 Windows 专有行为（junction、文件锁、只读属性），这些由 windows-ci 覆盖。
- 和上一个现场版本的对比测速、基线对比只能在私有仓本机跑，见 `quality/README.md`。
- 界面只用一套设计语言：按 docs/design-system.md 做（令牌在 tokens.css，不用中性灰；改完跑 quality/ui-consistency.mjs）；规范不够用先改规范再改代码。
- 设计上位文档在私有资料库（docs/overall-design.md），不在本仓。
