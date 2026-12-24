# 帮助页的源文件与截图脚本

平台“帮助”页（`/help`）和它的 PDF 都从这里生成：《介绍.md》讲平台是什么，《使用手册.md》讲怎么操作。截图由脚本在本机演示服务上自动生成，全部是虚构数据。界面或文字改了以后，按下面重跑一遍，不要手工截图。

```sh
VERSION=0.9.2 docs/manual/tools/start.sh /tmp/vr-manual  # 起演示服务（只监听本机，JFrog 用测试桩）
node docs/manual/tools/shots.mjs /tmp/vr-manual /tmp/vr-manual-shots # 截图；有一步失败就非 0 退出
node docs/manual/tools/build.mjs /tmp/vr-manual-shots # 生成 internal/helpdoc/
kill "$(cat /tmp/vr-manual/pid)"
```

- **谁能看到什么**：只有放在 `<!-- 公开 -->` 和 `<!-- /公开 -->` 之间的内容不登录就能看，没标的只给登录后的人看。标记要单独成段。`internal/web/help_test.go` 会核对公开版里没有登录后的标题和图。
- 只改了文字、界面没变时，也要重新跑 `build.mjs`，否则测试会红。
- 写到别的章节时用章节名，不用编号：两种身份看到的章节不一样。
- `ONLY='seal|jfrog' node …/shots.mjs …` 只跑名字匹配的步骤；步骤之间有先后依赖（先封版才能推送），整套重截时请用新的工作目录。
- 图上的红圈编号来自 `shots.mjs` 里的 `marks`，顺序要和正文步骤号一致。
- 正文引用了不存在的截图时，`build.mjs` 会报错退出。
- 系统需要有中文字体，否则截图里的汉字会变成方框。
- **图片和 PDF 不进仓库**：这是公开仓，门禁不允许二进制文件。它们生成在 `internal/helpdoc/assets/`（git 忽略），仓里只提交文字和校验清单 `assets.sha256`。没有它们也能编译和跑测试，只是帮助页没有图、没有“下载 PDF”。

## 打正式包

用脚本，不要手工放图再编译：

```sh
bash scripts/build-release.sh 0.9.2 <help-assets.zip> <输出目录>
```

它从干净的提交编译，放入图片，核对不多不少且和清单一致，编出 Windows exe，再从编好的 exe 里逐个核对图片，最后给出大小和 SHA-256。漏放、多放、放错都会停下。

直接 `go build` 也能编，但 `version-relay.exe version` 会提示“不是正式包”。
