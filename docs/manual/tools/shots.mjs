// 使用手册截图：对 start.sh 起的演示服务逐步操作并截图。
// 用法: node docs/manual/tools/shots.mjs <工作目录> <输出目录>
// 任何一步失败都会继续跑其余步骤，最后列出失败项并以非 0 退出，避免手册用上错图。
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";
import { randomBytes } from "node:crypto";
const [work, out] = process.argv.slice(2);
if (!work || !out) { console.error("用法: node shots.mjs <工作目录> <输出目录>"); process.exit(2); }
let chromium;
try { ({ chromium } = await import("playwright")); if (!fs.existsSync(chromium.executablePath())) throw 0; }
catch { ({ chromium } = createRequire("/opt/node22/lib/node_modules/")("playwright")); }
const base = process.env.BASE_URL || "http://127.0.0.1:18199";
const pass = fs.readFileSync(path.join(work, "pass"), "utf8");
const local = path.join(work, "local");
fs.mkdirSync(out, { recursive: true });
const failed = [];
const url = p => base + "/browse/" + p.split("/").map(encodeURIComponent).join("/") + "/";
const FORMAL = "示例网银/P2701/正式版本", FUNC = "示例网银/P2701/功能版本", OLD = "示例网银/P2612/正式版本", NEW = "示例柜面/P2701/功能版本";

const browser = await chromium.launch();
async function session(user) {
  const c = await browser.newContext({ viewport: { width: 1360, height: 850 }, deviceScaleFactor: 2, locale: "zh-CN", timezoneId: "Asia/Shanghai", colorScheme: "light", reducedMotion: "reduce" });
  await c.grantPermissions(["clipboard-read", "clipboard-write"]);
  const p = await c.newPage();
  p.setDefaultTimeout(8000);
  if (user) {
    await p.goto(base + "/login");
    await p.fill("[name=username]", user); await p.fill("[name=password]", pass);
    await Promise.all([p.waitForURL(u => !u.pathname.startsWith("/login")), p.click("button[type=submit]")]);
    await p.evaluate(() => localStorage.setItem("vr-hint-publish-first", "1"));
  }
  return p;
}
// marks 里的元素按顺序画上红圈编号，和手册正文的步骤号对应。放进浏览器顶层，弹框打开时也看得见。
async function mark(p, marks) {
  for (const [i, m] of marks.entries()) {
    await m.waitFor();
    const r = await m.boundingBox();
    await p.evaluate(([r, n]) => {
      const d = document.createElement("div");
      d.className = "vr-manual-mark"; d.popover = "manual";
      d.style.cssText = `all:initial;position:fixed;left:${r.x - 5}px;top:${r.y - 5}px;width:${r.width + 10}px;height:${r.height + 10}px;box-sizing:border-box;border:3px solid #d92d20;border-radius:12px;pointer-events:none;background:none;overflow:visible`;
      const b = document.createElement("div");
      b.textContent = n;
      b.style.cssText = `position:absolute;left:${r.x < 24 ? 0 : -22}px;top:${r.y < 24 ? 0 : -20}px;width:26px;height:26px;border-radius:50%;background:#d92d20;color:#fff;font:700 15px/26px sans-serif;text-align:center`;
      d.append(b); document.body.append(d); d.showPopover();
    }, [r, i + 1]);
  }
}
async function shot(p, name, o = {}) {
  await p.waitForTimeout(o.wait ?? 500);
  // 不留悬浮提示和输入光标
  if (!o.keepMouse) await p.mouse.move(2, 845);
  await p.waitForTimeout(150);
  if (o.marks) await mark(p, o.marks);
  await p.screenshot({ path: path.join(out, name + ".png"), fullPage: !!o.full, caret: "hide", ...(o.clip ? { clip: o.clip } : {}) });
  await p.evaluate(() => document.querySelectorAll(".vr-manual-mark").forEach(e => e.remove()));
  console.log("ok  ", name);
}
async function step(name, fn) {
  try { await fn(); } catch (e) { failed.push(name); console.log("FAIL", name, String(e.message).split("\n")[0]); }
}
const dlg = p => p.locator("dialog[open], [role=dialog]:visible, [role=alertdialog]:visible, .modal:visible").last();
const btn = (p, name) => p.getByRole("button", { name, exact: false }).first();
const item = (p, name) => p.getByRole("menuitem", { name }).first();
const sealBtn = p => p.locator("main").getByRole("button", { name: "封版", exact: true }).first();
// 有版本要先清理远端时，主按钮叫「继续上传」。
const PUSH = /上传到 JFrog|继续上传/;
async function seal(p, layer, name) {
  await p.goto(url(layer));
  await sealBtn(p).click();
  const ok = dlg(p).getByRole("button", { name: "封版", exact: true });
  if (name) await shot(p, name, { marks: [ok] });
  await ok.click();
  await p.getByRole("button", { name: PUSH }).first().waitFor({ timeout: 30000 });
  await p.waitForLoadState("networkidle");
}

// 用内容而不是路径喂文件：系统 locale 不是 UTF-8 时，浏览器会悄悄丢掉中文路径。
const asFile = f => ({ name: path.basename(f), mimeType: "application/octet-stream", buffer: fs.readFileSync(f) });
const only = process.env.ONLY ? new RegExp(process.env.ONLY) : null;
const run = (n, f) => (only && !only.test(n)) ? null : step(n, f);

const anon0 = await session(null);
await run("login", async () => { await anon0.goto(base + "/login"); await shot(anon0, "login"); });

const u = await session("demouser");
await run("usermenu", async () => {
  await u.goto(base + "/browse/");
  await u.locator("header").getByRole("button", { name: /示例版本员|用户|账号/ }).first().click(); await shot(u, "user-menu", { marks: [u.locator("header").getByRole("button", { name: /示例版本员|用户|账号/ }).first(), item(u, "修改密码")] });
  await item(u, "修改密码").click(); await shot(u, "password");
});
await run("mkdir", async () => {
  await u.goto(url("示例柜面")); await btn(u, "新建文件夹").click();
  await u.getByRole("textbox", { name: /文件夹名称/ }).first().fill("P2702"); await shot(u, "mkdir", { marks: [btn(u, "新建文件夹"), u.getByRole("textbox", { name: /文件夹名称/ }).first()] });
});
await run("upload", async () => {
  await u.goto(url(NEW));
  await btn(u, /^上传/).click(); await shot(u, "upload-menu", { marks: [btn(u, /^上传/), item(u, /上传文件夹/)] });
  for (const d of fs.readdirSync(local).filter(x => x.startsWith("DEMO-"))) {
    if (!(await item(u, /上传文件夹/).isVisible())) await btn(u, /^上传/).click();
    const [fc] = await Promise.all([u.waitForEvent("filechooser"), item(u, /上传文件夹/).click()]);
    await fc.setFiles(path.join(local, d)); await u.waitForTimeout(300);
  }
  await u.waitForTimeout(3500); await shot(u, "upload-queue", { marks: [btn(u, /稍后再说/)] });
});
await run("conflict", async () => {
  const v = "示例手机银行/P2701/功能版本/DEMO-M-APP_V02.1Y_B41.01";
  await u.goto(url(v)); await btn(u, /^上传/).click();
  const [fc] = await Promise.all([u.waitForEvent("filechooser"), item(u, /上传文件(?!夹)/).click()]);
  await fc.setFiles(asFile(path.join(work, "root", v, "demo-app.zip"))); await u.getByText(/将被替换|确认是否替换/).first().waitFor();
  await shot(u, "upload-conflict", { marks: [btn(u, "开始替换上传"), btn(u, /不替换，跳过/)] });
});
await run("one-click", async () => {
  await u.goto(url(NEW)); await btn(u, "完成并发布").click();
  await shot(u, "one-click", { marks: [dlg(u).getByRole("button", { name: "完成并发布" })] });
});
await run("seal", async () => {
  await u.goto(url(NEW)); await shot(u, "layer-unsealed", { full: true, marks: [u.locator("main").getByText(/个文件/).first().locator("xpath=.."), sealBtn(u)] });
  await seal(u, NEW, "seal-confirm"); await u.goto(url(NEW)); await shot(u, "layer-sealed", { wait: 1500, full: true });
});
await run("seal-old", async () => { await seal(u, OLD); });
await run("seal-formal", async () => { await seal(u, FORMAL); });
await run("seal-func", async () => { await seal(u, FUNC); });

await run("jfrog", async () => {
  await u.goto(url(FORMAL)); await btn(u, PUSH).click();
  await u.waitForTimeout(2500); await shot(u, "jfrog-pick", { marks: [dlg(u).getByRole("checkbox").first(), dlg(u).getByText("需先清理远端", { exact: true }).first(), dlg(u).getByRole("button", { name: /确认上传|开始上传|^上传/ }).last()] });
  await dlg(u).getByRole("button", { name: /确认上传|开始上传|^上传/ }).last().click();
  await u.waitForTimeout(1500); await shot(u, "jfrog-running");
  await dlg(u).getByText(/全部已|部分完成|完成/).first().waitFor({ timeout: 40000 }).catch(() => {});
  await u.goto(url(FORMAL)); await u.waitForTimeout(1500); await shot(u, "jfrog-done", { full: true, marks: [u.locator("main").getByText("已上传", { exact: true }).first()] });
  await u.getByText("展开明细").first().click();
  await shot(u, "jfrog-blocked", { full: true, marks: [u.locator("main").getByText("需先清理远端", { exact: true }).first(), btn(u, "复制路径")] });
});
await run("verify", async () => {
  await u.goto(url(NEW)); await btn(u, "更多操作").click(); await shot(u, "layer-more", { marks: [btn(u, "更多操作"), item(u, "校验完整性"), item(u, "历史封版记录")] });
  await item(u, "校验完整性").click(); await u.waitForTimeout(1500); await shot(u, "verify");
});
await run("unseal", async () => {
  await u.goto(url(NEW)); await btn(u, "更多操作").click(); await item(u, "解封").click(); await shot(u, "unseal", { marks: [dlg(u).getByRole("textbox").first(), dlg(u).getByRole("button", { name: /^解封/ }).last()] });
});

const a = await session("demoadmin");
await run("clean-old", async () => {
  await a.goto(url(FUNC)); await a.waitForTimeout(1200); await btn(a, /清理 \d+ 个旧版/).click(); await shot(a, "clean-old", { wait: 1200, marks: [dlg(a).getByRole("heading").first(), dlg(a).getByRole("button", { name: /^清理/ }).last()] });
});
await run("delete", async () => {
  await a.goto(url(FUNC)); await a.waitForTimeout(1200);
  await a.getByRole("button", { name: /^删除版本文件夹/ }).first().click(); await shot(a, "delete-version", { wait: 1200, marks: [dlg(a).getByRole("textbox").first(), dlg(a).getByRole("button", { name: /删除本版本/ }).last()] });
});
await run("diff", async () => {
  await u.goto(base + "/diff?target=" + encodeURIComponent(FORMAL + "/DEMO-G-IFS_V01.1Y_B53"));
  await u.locator(".df-plan-table").waitFor();
  await shot(u, "diff-home", { wait: 800, full: true, clip: { x: 0, y: 0, width: 1360, height: 1080 }, marks: [u.locator("#sel-new-snap").locator("xpath=.."), u.locator('[data-pick="all"]').locator("xpath=.."), btn(u, "开始比对")] });
  await btn(u, "开始比对").click(); await u.waitForURL(x => x.pathname.startsWith("/diff/"), { timeout: 30000 });
  await u.locator("#diff-overview-body").waitFor(); await shot(u, "diff-report", { marks: [u.getByText(/^新增 \d/).first(), u.getByRole("tablist").first()] });
  await u.getByRole("tab", { name: /SQL|变更清单/ }).first().click(); await shot(u, "diff-sql", { wait: 1200 });
});
await run("own-jars", async () => {
  await a.goto(base + "/diff"); await a.locator("#diff-own-box > summary").click(); await a.locator("#diff-own-box textarea").waitFor(); await a.waitForTimeout(600);
  await a.locator("#diff-own-box").scrollIntoViewIfNeeded();
  await shot(a, "admin-own-jars", { marks: [a.locator("#diff-own-box input[type=checkbox]").first().locator("xpath=../.."), a.locator("#diff-own-box textarea"), btn(a, "保存名单")] });
});
await run("share", async () => {
  await u.goto(base + "/share");
  const [fc] = await Promise.all([u.waitForEvent("filechooser"), btn(u, "上传文件").click()]);
  await fc.setFiles(["操作指引.txt", "示例工具包.zip"].map(n => asFile(path.join(local, n))));
  await u.getByRole("link", { name: "操作指引.txt" }).or(u.getByText("操作指引.txt")).last().waitFor();
  await u.waitForTimeout(1500); await shot(u, "share-user", { marks: [btn(u, "上传文件"), btn(u, /^删除/)] });
});
await run("jfrog-path", async () => { await a.goto(base + "/settings/jfrog"); await shot(a, "admin-jfrog-path", { wait: 1200, marks: [a.locator("main").getByRole("textbox").first(), a.getByText("实时展开预览").first()] }); });
await run("space", async () => {
  await a.goto(base + "/settings/space"); await a.waitForTimeout(1200);
  await a.getByRole("checkbox", { name: /P2612/ }).first().check({ force: true }); await a.waitForTimeout(1200); await shot(a, "admin-space-select", { marks: [a.getByText("P2612").first(), btn(a, "删除所选")] });
});
await run("access", async () => { await a.goto(base + "/settings/access"); await shot(a, "admin-access", { wait: 1200, marks: [a.getByText("已开").first(), a.getByText("免登录", { exact: true }).first()] }); });
await run("users", async () => {
  await a.goto(base + "/admin/users"); await shot(a, "admin-users", { wait: 1200, marks: [btn(a, "新增版本管理员"), a.getByRole("button", { name: /编辑/ }).first()] });
  await btn(a, "新增版本管理员").click(); await shot(a, "admin-user-new");
});
await run("token", async () => {
  await a.goto(base + "/admin/users"); await btn(a, "新建令牌").click(); await shot(a, "admin-token", { wait: 700, marks: [a.getByRole("textbox", { name: /令牌名称/ }).or(a.getByPlaceholder(/release-pilot/)).first(), btn(a, "创建 API 令牌")] });
});
await run("audit", async () => { await a.goto(base + "/admin/audit"); await shot(a, "admin-audit", { wait: 1500, marks: [a.getByRole("button", { name: "查询", exact: true }).first()] }); });

await run("resume", async () => {
  // 放在最后：没传完的记录会让每一页右下角都多一个提示。
  // 让第一块传上去、其余的卡住，截“正在传”；再刷新页面，截“未传完”。
  const v = "示例手机银行/P2701/功能版本/DEMO-M-APP_V02.1Y_B41.01";
  let sent = 0;
  await u.context().route("**/api/upload/chunk*", async r => { if (sent++ < 1) await r.continue(); });
  await u.goto(url(v)); await btn(u, /^上传/).click();
  const [fc] = await Promise.all([u.waitForEvent("filechooser"), item(u, /上传文件(?!夹)/).click()]);
  await fc.setFiles({ name: "示例大文件.zip", mimeType: "application/zip", buffer: randomBytes(40 * 1024 * 1024) });
  await u.getByText(/已传 [1-9]/).first().waitFor({ timeout: 15000 });
  await shot(u, "upload-running", { marks: [u.getByText(/已传 [1-9]/).first(), btn(u, "全部暂停")] });
  u.once("dialog", d => d.accept());
  await u.goto(url(v)); await u.context().unroute("**/api/upload/chunk*");
  await btn(u, /个文件未传完/).click();
  await shot(u, "upload-resume", { wait: 900, marks: [btn(u, /^续传/), btn(u, /^放弃/)] });
});
const g = await session(null);
await run("anon-home", async () => { await g.goto(base + "/browse/"); await shot(g, "anon-home", { marks: [g.getByText("全部项目").first(), g.getByText("最新发布").first()] }); });
await run("anon-search", async () => {
  await g.locator("header input[type=search]").first().fill("B53"); await shot(g, "anon-search", { wait: 1200, marks: [g.locator("header input[type=search]").first()] });
});
await run("anon-layer", async () => { await g.goto(url(FORMAL)); await shot(g, "anon-layer", { marks: [g.locator("main").getByText("已封版", { exact: true }).first(), g.locator("main").getByRole("link", { name: "打包下载" }).first(), g.locator("article").getByRole("link", { name: /打包下载/ }).first()] }); });
await run("anon-version", async () => { await g.goto(url(FORMAL + "/DEMO-G-IFS_V01.1Y_B53")); await shot(g, "anon-version", { marks: [g.getByRole("link", { name: /^下载/ }).first(), g.getByRole("button", { name: /复制.*链接/ }).first()] }); });
await run("anon-pkg", async () => {
  await g.goto(url(FORMAL + "/DEMO-G-IFS_V01.1Y_B53/app")); 
  await g.locator("main").getByRole("button", { name: /包内|浏览/ }).first().click(); await shot(g, "anon-pkg", { wait: 1500, marks: [g.getByText("mapper").first(), g.getByPlaceholder(/搜索文件名|类名（/).last()] });
});

await browser.close();
if (failed.length) { console.log("失败步骤: " + failed.join(", ")); process.exit(1); }
