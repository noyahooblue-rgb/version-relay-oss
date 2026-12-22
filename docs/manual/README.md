# 使用手册的源文件与截图脚本

正文在《使用手册.md》，截图由脚本在本机演示服务上自动生成，全部是虚构数据。界面改了文字或布局后，按下面重跑一遍，不要手工截图。

```sh
docs/manual/tools/start.sh /tmp/vr-manual                          # 起演示服务（只监听本机，JFrog 用测试桩）
node docs/manual/tools/shots.mjs /tmp/vr-manual /tmp/vr-manual-shots # 截图；有一步失败就非 0 退出
node docs/manual/tools/build.mjs /tmp/vr-manual-shots /tmp/vr-manual-out # 生成单文件网页和 PDF
kill "$(cat /tmp/vr-manual/pid)"
```

- `ONLY='seal|jfrog' node …/shots.mjs …` 只跑名字匹配的步骤；步骤之间有先后依赖（先封版才能推送），整套重截时请用新的工作目录。
- 图上的红圈编号来自 `shots.mjs` 里的 `marks`，顺序要和正文步骤号一致。
- 正文引用了不存在的截图时，`build.mjs` 会报错退出。
- 系统需要有中文字体，否则截图里的汉字会变成方框。
- 截图和成品不提交进仓库。
