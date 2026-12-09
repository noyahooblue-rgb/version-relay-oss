# 发布门禁（tools/）

- `python3 tools/gate.py [目录]`：扫描 git 跟踪的全部文件（也就是会被公开的内容）。规则：IP 字面量（只允许 127.0.0.0/8、0.0.0.0 和 RFC 5737 文档段）、令牌与私钥形态、URL 里的账号口令、非 noreply/示例域的邮箱、二进制文件、非 UTF-8 文本（照样解码扫描并另报一条）、各扫描工具的抑制标记和忽略文件，以及 `.github/` 下工作流的规则（不得引用 secrets、不得用 pull_request_target / workflow_run / self-hosted、顶层必须显式 `permissions: contents: read`、不得有 write 权限、action 必须固定到完整提交哈希、产物保留期最多 7 天）。
- 没有任何豁免方式：没有注释标记、没有路径白名单，门禁自己的源码和测试同样被扫描。输出只有规则、文件和行号，不回显命中内容（公开仓的 CI 日志是公开的）。
- `python3 tools/keyword_scan.py [目录]`：关键词清单放在仓库外，路径由环境变量 `VR_GATE_KEYWORDS_FILE` 给出（每行一个关键词，或 `类别<TAB>关键词`）。只输出 `文件:行: 类别`，不输出关键词和命中原文；没设变量、清单为空或清单在仓库里都拒绝运行（退出码 2），不会报"干净"。CI 里没有清单，这一步由持有清单的人在本机跑。
- `python3 tools/check_identity.py [目录]`：历史里每个提交的作者和提交者都必须是 GitHub noreply 地址。
- 提交前钩子：`git config core.hooksPath .githooks`，提交前检查 `user.email`、跑门禁，设置了 `VR_GATE_KEYWORDS_FILE` 时再跑关键词扫描。CI（`.github/workflows/gate.yml`）对每次 push 和 PR 再跑一遍。
- 自测：`python3 -m unittest discover -s tools/tests -v`。
