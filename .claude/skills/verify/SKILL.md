---
name: verify
description: 在本机起一个带虚构数据的 VersionRelay 服务，用浏览器或 curl 亲眼确认改动生效。改了页面、接口或上传流程后使用。
---

# 起服务并验证改动

单测通过不代表页面真接上了。改了页面、接口或上传流程，就按下面起一个服务亲眼看一遍。

1. 构建：`CGO_ENABLED=0 go build -trimpath -o /tmp/version-relay .`
2. 造虚构数据和配置：照 `.github/workflows/quality-gates.yml` 里 "start server + smoke" 一步的写法，在 `/tmp/vr-root` 下建 DEMO- 前缀的目录和小 jar，写 `/tmp/version-relay.yaml`（listen 用 `127.0.0.1:18099`）。
3. 建管理员：`printf '%s\n' "$PASS" | /tmp/version-relay useradd -config /tmp/version-relay.yaml --password-stdin smokeadmin`，再 `user role ... admin`、`user ip add ... 127.0.0.1`。密码随机生成，不写进任何文件。
4. 后台起服务：`/tmp/version-relay serve -config /tmp/version-relay.yaml > /tmp/vr.log 2>&1 &`，等 `curl -sf http://127.0.0.1:18099/api/health` 返回。
5. 看效果：`BASE_URL=http://127.0.0.1:18099 SMOKE_USER=smokeadmin SMOKE_PASS=$PASS node quality/browser-smoke.mjs`（控制台零 error 才算过），或用 Playwright 截图看改动的那一页。截图给人看用 deviceScaleFactor 2，浅色深色各一张。
6. 看完停掉自己起的服务（按进程号）。

不能做的：不连真实 JFrog，不用真实地址或账号；上传相关只用 `internal/jfrog/testdata/jfrogstub` 桩或 quality/ 里的 Docker Artifactory 脚本。
