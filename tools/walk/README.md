# 走查套件（发版门禁）

无头 Chromium（playwright-core）驱动的真实浏览器走查。M5 的 P0 教训：
前端缺陷（脚本命名空间、接口路径写错）在 Go 测试全绿时全部漏网，
只有真浏览器走查能抓——因此本套件是**每个发布候选（rc）的必跑门禁**
（登记于 plan-0.8.0 §11），跑完把日志与截图归档进交付材料。

## 前置

1. 一个本地**夹具实例**在跑（走查专用账号与数据，绝不指向生产）：
   - 账号：walk-admin（系统管理员）、walk-user（版本管理员，绑定
     198.19.0.0/24）、walk-legacy（过渡账号，不限 IP）；
   - 数据：项目「走查项目」/ 批次 B2026 / 正式版本（WALK_1.0.0_B2026、
     WALK_1.0.1_B2026）与功能版本（WALK_1.1.0-beta_B2026、
     WALK_1.1.0-beta2_B2026 等），功能版本层已封版；
   - JFrog 替身（internal/jfrog/testdata/jfrogstub）带状态文件，
     故障注入旋钮见替身源码头注释（JFROG_STUB_SEARCH_DELAY_MS、
     JFROG_STUB_SEARCH_GARBAGE、JFROG_STUB_SEARCH_HTML_ERR、JFROG_STUB_UPLOAD_DELAY_MS 等，
     旋钮是**服务进程**的环境变量，切换旋钮需重启夹具实例）。
2. `npm install`（只装 playwright-core，无浏览器下载）+ 一个
   Chromium 可执行文件（VR_CHROME 指定）。

## 运行

```sh
cd tools/walk
export VR_WALK_BASE=http://127.0.0.1:18099   # 夹具实例地址
export VR_WALK_USER=walk-legacy              # 默认即此
export VR_WALK_PASS='<夹具账号密码>'          # 必填，套件不含任何凭据
export VR_FIXTURE_DIR='<夹具实例目录>'        # c2/c4 需要（storage/ 与状态文件）
export VR_WALK_OUT=./out                     # 日志与截图输出
node c1.js        # 键盘可达与焦点管理（上传夹具文件默认建在系统临时
                  #   目录 vr-walk-c1.txt，可用 VR_C1_FILE 指定路径；
                  #   另 c1-locked.js：已锁定胶囊，
                  #   需先停服、用 patch-lock.py lock 造锁定态再启服）
node c2.js        # 危险确认逐个枚举：默认不聚焦危险按钮、回车不执行
node c3.js        # reduced-motion 全量（getAnimations 断言）+ 深色冷启动首帧
node c4.js        # 非安全上下文复制回退（页内摘除 Clipboard API 模拟）
                  #   + IP 绑定登录拒绝与当前 IP 提示
node c6.js        # 撤销删除后回收区无残留（配合 Go 侧 TestM5C6*）
node c7-1.js      # 替身 JFROG_STUB_SEARCH_DELAY_MS=4000：慢响应下复检不重叠
node c7-2.js      # 替身 JFROG_STUB_SEARCH_GARBAGE=1 / JFROG_STUB_SEARCH_HTML_ERR=1 两轮：
                  #   MODE=garbage / MODE=htmlerr node c7-2.js
node c7-3.js      # 数千条不一致清单：渲染截断 200 + 复制全部
                  #   （先 VR_STUB_STATE=… python3 seed-remote.py bogus <夹> 3000）
node c7-4.js      # 替身 JFROG_STUB_SEARCH_DELAY_MS=2000：长任务中会话过期提示 +
                  #   停止任务确认（C2 补项）；结束时自动把夹具密码改回
                  #   前置：至少一个版本文件夹须可上传（预检 empty/resume）。
                  #   p2-version 跑过后 dev 的远端条目被其用例改成不一致
                  #   （blocked），跑 c7-4 前先从替身状态文件删掉
                  #   example-repo/WALK_1.2.0-dev_B2026/ 前缀的全部条目，
                  #   把 dev 恢复成「未上传」再跑（操作员动作，同 seed-remote）
node fb10-structure.js # FB-10(a) 结构断言 ：每页每个主要
                  #   状态的关键组件存在性/顺序/数量——发布页已封版与未
                  #   封版两态（Hero + 四步步骤条 + aria-current + 单主
                  #   按钮 + 已封版无写按钮 + 卡片网格每卡一主胶囊）、
                  #   版本文件夹页、空间页、审计页、管理页、设置页、
                  #   未登录态；内含 N-03(a) 未封版层步骤悬停断言。
                  #   只读，一条命令全绿，失败行带页/状态/组件名。
node g1-browse-audit.js # 0.8.2 UI 第一组：浏览页 §3 第 0–2 级卡片
                  #   （B1 类型层行、项目/批次/类型层删除统一流程、R10
                  #   发布页「删除本层」）+ 审计页 §8（筛选/翻页/旧格式/
                  #   超限原文/403 不白屏）+ G1-2 History 三断言；
                  #   需 VR_FIXTURE_DIR + 系统管理员账号（默认
                  #   walk-legacy 即系统管理员角色）；功能版本层已
                  #   封版、审计壳已注册，排 c4 之后任意位置（与
                  #   p1-publish 同）；在存储里临时建 走查G1 /
                  #   走查G1X / 走查G1B，退出时恢复回收区、删目录
                  #   并重新校准
node g2-admin-settings.js # 0.8.2 UI 第二组：管理页 §7（F8 横幅与
                  #   「只看这些」焦点、行菜单 Esc 关 + 焦点回按钮、
                  #   删除账号输名重确认）+ 设置页 §6（浮动条出现/
                  #   放弃修改/非法禁用保存、revision 冲突不覆盖）+
                  #   两页版本管理员只读形态；VR_WALK_USER 须系统
                  #   管理员（默认 walk-admin），只读段用
                  #   VR_WALK_RO_USER（默认 walk-user，其 IP 绑定
                  #   198.19.0.0/24，走查机须在段内）；退出时删探针
                  #   账号、恢复路径模板，可在任意位置跑
node p3-space.js  # 0.8.2 UI p3 空间页：F4 多选预览读数、受阻行置灰、
                  #   batch_blocked →「去掉这 N 项后继续删除其余」重新预览 +
                  #   重输确认、逐项结果、本页胶囊；需 VR_FIXTURE_DIR +
                  #   系统管理员夹具账号；在存储里临时建「走查P3」，
                  #   退出时中止全部预留/会话、恢复回收区、删目录并重新校准，
                  #   可在任意位置跑
node p6-landing.js # B-1 回归门禁（0.8.2 后端走查条件）：封版中途打开
                  #   页面，进度条数值必须随时间推进、任务结束页面
                  #   自动刷新进已封版态（修复前停在落地快照、像卡死）。
                  #   需夹具以 seal.read_limit_mb_s: 1 的专用配置单独
                  #   启动（把封版拉长到约 25 秒）；脚本在存储里临时
                  #   建 走查项目/WALKB1，退出时解封并删目录
node b1-space.js  # B1 空间预留门禁：把上限临时
                  #   压到「已用 + 1 MiB」，2+1 MiB 两文件整批被拒——不开始、
                  #   提示数字（本次/剩余/还差）正确、无落盘、无悬挂预留，
                  #   「去清理空间」跳 /settings/space；进入时记录上限与
                  #   功能层封版态、退出时原样恢复（需系统管理员夹具账号）
node main-flow.js # 端到端主流程（终检 N2 补）：匿名浏览 → 登录 →
                  #   上传队列入队 → 封版 → JFrog 上传撞拦截卡 → 拦截卡
                  #   自动复检 → 清理远端后翻「可上传（重新检查已通过）」
                  #   → 卡上按钮重传至「已上传」→ 删文件并撤销恢复；
                  #   进入时记录功能层封版态与 beta 夹远端改坏预设，
                  #   退出时原样恢复，可在任意套件顺序位置运行
node rc3-expiry.js # rc3 预留过期门禁（rc2 增量复核第 1 项）：需夹具以
                  #   reserve_idle_minutes=1 重启后单独跑（其余脚本用默认
                  #   10 分钟）。A 长队列（4×160MB、CPU 限速拉长哈希与
                  #   传输至数分钟）整批传完且预留归零；B 请求拦截把
                  #   首个 init 打成「预留已过期」404（code session_not_found），队列须自动重预留
                  #   一次并重试成功；C 重预留被 409 拒绝时条目走超限
                  #   提示（顶部提示 + 空间不足），不是通用上传失败。
                  #   进入时记录功能层封版态、退出时恢复，排在全套最后跑
```

每个脚本以退出码报告成败（0 = 全 PASS），断言明细与截图落在
VR_WALK_OUT（walk.log + *.png）。

## 夹具状态契约（各脚本的前置状态）

- **c1 / c3 / c6**：功能版本层**未封版**（c6 要往版本文件夹里写文件；
  c2 的删除/R4 探针同样要写，起始亦须未封版，封版/解封由其用例自理）。
- **c4 / c7-***：功能版本层**已封版**且 JFrog 替身在跑；c4 会把两个
  beta 夹的远端哈希改坏再复检造拦截卡（跑完远端保持不一致，下一个
  脚本若需干净远端，先按夹具状态文件把哈希改回或重传）。
- **b1-space**：进入时记录存储上限与功能版本层封版态、退出时原样
  恢复；运行需系统管理员夹具账号（存储上限为系统管理员专属接口）。
- **g1-browse-audit**：功能版本层**已封版**（G1-2 History 断言靠注入
  行，不需要真实 History 文件夹）、审计页壳路由已注册；需
  VR_FIXTURE_DIR 与系统管理员账号（重新校准与审计列表）；在存储里
  临时建 走查G1 / 走查G1X / 走查G1B 三个探针项目，退出时从回收区
  恢复、删目录并重新校准，不留预留；排在 c4 之后任意位置。
- **main-flow**：进入时记录功能版本层封版态与 beta 夹远端改坏预设，
  退出时原样恢复（层封版态、beta 夹 发布说明.md 远端改坏哈希），
  对其余脚本的契约无影响；前置仅需 beta 夹远端改坏预设在位
  （与 c4 跑完后的状态相同）。
- **rc3-expiry**：夹具须以 `reserve_idle_minutes: 1` 重启（其余
  脚本跑完后单独切换配置再跑本脚本，跑完恢复 10）；功能版本层
  封版态进入时记录、退出时恢复；A 段在夹具目录内临时生成
  640MB 探针文件（退出时删除），需 VR_FIXTURE_DIR。
- 建议顺序：c1 → c1-locked → c2 → c3 → c6 →（封版）→ c4 → c7-3 →
  c7-1 → c7-2 → c7-4，与 M5 条件检查的实跑顺序一致。

## 注意

- c7-4 会真实改动夹具账号密码再改回；中途失败时按 README 的
  账号表用管理 CLI 或直接恢复夹具 data/users.json。
- c4 的「非回环来源」在本开发沙箱内无法真实构造（NAT/网关限制），
  套件以页内摘除 Clipboard API 等价模拟非安全上下文；真实局域网
  来源的复制与 IP 绑定登录实测在 M8 现场清单里（见 plan §16）。
- 夹具实例的启停与旋钮切换是操作员动作，套件本身不启停服务。
