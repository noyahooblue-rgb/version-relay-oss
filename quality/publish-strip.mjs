// 发布条的每个阶段：标题、按钮、四步、勾选条要说同一件事（docs/design-system.md §4 发布条）。
// 封版前用真数据；封版后的状态改写 /api/jfrog/latest 的应答来摆，不需要 JFrog。
// 用法：BASE_URL=… SMOKE_USER=… SMOKE_PASS=… [STRIP_OUT=截图目录] node quality/publish-strip.mjs
// 需要 browser-smoke.mjs 先跑过（它会封版 DEMO-BATCH2）。
import { chromium } from "playwright";
import { mkdirSync } from "node:fs";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const out = process.env.STRIP_OUT;
const layer = (batch) => base + "/browse/" + ["DEMO-PROJ", batch, "正式版本"].map(encodeURIComponent).join("/");
if (out) mkdirSync(out, { recursive: true });
let failed = 0;
const check = (ok, what) => { console.log((ok ? "PASS " : "FAIL ") + what); if (!ok) failed++; };

const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL });
const page = await browser.newPage({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: out ? 2 : 1 });
page.setDefaultTimeout(15000);
const errors = [];
page.on("pageerror", (e) => errors.push(e.message));
await page.goto(base + "/login");
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([page.waitForURL((u) => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);

let scene = null; // { rows: [[status_key, status_text], …], task, pipeline }
const WORDS = { uploaded: "已上传", not_uploaded: "未上传", failed_retry: "失败（可重试）", blocked: "需先清理远端", stopped: "已停止（可续传）", extra: "有清单外文件", uploaded_old: "已上传到旧路径", stale: "待重传" };
const task = (state, names) => ({
  task_id: "demo-task", state, user: "demo", user_name: "演示用户", created_at: "2026-01-02T03:04:05Z", started_at: "2026-01-02T03:04:05Z", finished_at: "2026-01-02T03:14:05Z",
  total_bytes: 4096, done_bytes: state === "running" ? 1024 : 4096,
  folders: names.map((name, i) => ({ name, file_count: 1, ...(state === "running" && i ? { phase: "上传中", live_bytes: 512 } : { outcome: "uploaded" }) })),
});
await page.route("**/api/jfrog/latest", async (r) => {
  if (!scene) return r.continue();
  const res = await r.fetch(), body = await res.json();
  body.self_check = { available: true };
  body.folder_status = body.folder_status.filter((f) => !f.history).map((f, i) => {
    const key = scene.rows[i % scene.rows.length];
    return { ...f, status_key: key, status_text: WORDS[key], blocked: undefined, active_phase: "", local_missing: !!scene.missing };
  });
  body.task = scene.task ? task(scene.task, body.folder_status.map((f) => f.name)) : null;
  return r.fulfill({ response: res, json: body });
});
await page.route("**/api/jfrog/status", (r) => r.fulfill({ json: task("running", ["DEMO-1", "DEMO-2", "DEMO-3"]) }));
await page.route("**/api/publish/status", (r) => r.fulfill({ json: scene && scene.pipeline ? { ok: true, found: true, pipeline: scene.pipeline } : { ok: true, found: false } }));

const read = () => page.evaluate(() => {
  const seen = (e) => !!e && e.getClientRects().length > 0 && getComputedStyle(e).visibility !== "hidden";
  const s = document.getElementById("pub-strip");
  return {
    title: document.getElementById("strip-title").textContent,
    text: s.innerText,
    primary: [...s.querySelectorAll(".btn-primary")].filter(seen).map((b) => b.innerText.trim()),
    other: [...s.querySelectorAll(".strip-main .btn:not(.btn-primary)")].filter(seen).map((b) => b.innerText.trim()),
    steps: [...s.querySelectorAll(".step")].map((x) => x.dataset.state).join(" "),
    now: [...s.querySelectorAll('[aria-current="step"]')].map((x) => x.dataset.step).join(" "),
    prog: seen(document.getElementById("strip-prog")) ? document.getElementById("strip-prog").innerText : "",
    pick: seen(document.getElementById("sel-all")),
    hint: seen(document.getElementById("first-hint")),
    last: seen(document.getElementById("jfrog-lasttask")),
    boxes: [...document.querySelectorAll("#jfrog-detail .vf-card .check")].filter(seen).length,
    // 勾的底色：真正做完的一步要和当前、没到的一眼分得开
    bg: Object.fromEntries([...s.querySelectorAll(".step")].map((x) => [x.dataset.step, getComputedStyle(x.querySelector(".n")).backgroundColor])),
    over: document.documentElement.scrollWidth > document.documentElement.clientWidth,
  };
});
const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
async function stage(name, batch, s, want) {
  scene = s;
  await page.goto(layer(batch));
  await page.waitForSelector("#jfrog-detail .vf-card[data-folder]");
  await page.waitForTimeout(900);
  const got = await read();
  for (const k of Object.keys(want)) {
    const w = want[k], ok = w instanceof RegExp ? w.test(got[k]) : same(got[k], w);
    check(ok, `${name} · ${k}：` + (ok ? String(w) : `应为 ${w}，实际 ${JSON.stringify(got[k])}`));
  }
  if (out) {
    for (const [look, width, theme] of [["浅色", 1280, "light"], ["深色", 1280, "dark"], ["手机", 390, "light"]]) {
      await page.setViewportSize({ width, height: 900 });
      await page.evaluate((t) => document.documentElement.setAttribute("data-theme", t), theme);
      await page.waitForTimeout(300);
      await page.locator("#pub-strip").screenshot({ path: `${out}/${name}-${look}.png` });
    }
    await page.setViewportSize({ width: 390, height: 900 });
    check(!(await read()).over, `${name} · 手机上不横向溢出`);
    await page.setViewportSize({ width: 1280, height: 900 });
  }
  return got;
}

const ONE = "完成并发布", UP = "上传到 JFrog", REC = "查看上传记录";
await stage("未封版", "DEMO-BATCH", null, { title: "还没有封版", primary: ["封版"], other: [ONE], steps: "done current todo todo", now: "seal", pick: false, hint: true });
const B = "DEMO-BATCH2";
await stage("待上传", B, { rows: ["not_uploaded"] }, { title: "已封版，可以上传到 JFrog", primary: [UP], other: [ONE], steps: "done done todo current", now: "jfrog", pick: true, hint: false });
await stage("传了一部分", B, { rows: ["uploaded", "not_uploaded"], task: "done" }, { title: "还有 1 个版本没有上传到 JFrog", primary: [UP], steps: "done done done current", now: "jfrog", pick: true });
await stage("路径改过", B, { rows: ["uploaded_old"], task: "done" }, { title: "3 个版本只传到了旧路径", text: /新路径上还没有.*旧路径上的会一直保留/, primary: [UP], pick: true });
await stage("改过内容", B, { rows: ["uploaded", "stale", "uploaded_old"], task: "done" }, { title: "还有 2 个版本没有上传到 JFrog", text: /1 个内容改过.*1 个只传到了旧路径.*1 个已上传/, primary: [UP] });
await stage("本地缺失", B, { rows: ["not_uploaded"], missing: true }, { title: "没有可以上传的版本", text: /3 个本地文件夹缺失/, primary: [], other: [], pick: false });
await stage("上传中", B, { rows: ["not_uploaded"], task: "running", pipeline: { id: "demo", state: "publishing", stage: "uploading" } }, { title: "正在上传到 JFrog", text: /3 个版本，已处理完 1 个/, primary: ["查看上传进度"], other: [], steps: "done done done current", now: "jfrog", pick: false, hint: false, prog: "2.0 KB / 4.0 KB · 50%" });
await stage("发布预检", B, { rows: ["not_uploaded"], pipeline: { id: "demo", state: "publishing", stage: "precheck" } }, { title: "正在发布", primary: [], other: [], now: "jfrog", pick: false });
await stage("部分失败", B, { rows: ["uploaded", "failed_retry", "blocked"], task: "partial" }, { title: "2 个版本需要处理", text: /1 个没传成.*1 个要先请 JFrog 管理员清理远端.*1 个已上传/, primary: ["继续上传"], other: [REC], steps: "done done done partial", now: "jfrog", pick: true, last: true });
await stage("只剩要清理的", B, { rows: ["uploaded", "blocked"], task: "partial" }, { title: "1 个版本需要处理", primary: ["查看并重新检查"], other: [REC], steps: "done done done partial", pick: false });
await stage("有多余文件", B, { rows: ["uploaded", "extra"], task: "done_with_extras" }, { title: "1 个版本需要处理", text: /清单外的文件/, pick: false });
const done = await stage("全部完成", B, { rows: ["uploaded"], task: "done", pipeline: { id: "demo", state: "published" } }, { title: "全部版本都已上传到 JFrog", text: /由 演示用户 发起/, primary: [], other: [REC, "重新核对"], steps: "done done done done", now: "", pick: false, hint: false, last: false, prog: "", boxes: 0 });
check(!/已发布|上传完成/.test(done.text), "全部完成 · 同一句话不说两遍");
check(done.bg.seal === done.bg.jfrog && done.bg.verify !== done.bg.seal, "全部完成 · 开发验证不画成和做完的步骤一样");
await page.click("#btn-jfrog-record").catch(() => {});
check(await page.locator("#jfrog-sheet.is-open").count() === 1, "全部完成 · 能再打开上传记录");

// 「完成并发布」的过程：流水 2.5 秒问一次，发布条要跟着流水走，不等 20 秒一次的整页刷新。
const pub = (state, stage, more) => ({ id: "demo", state, stage, created_at: "2026-01-02T03:04:00Z", updated_at: "2099-01-01T00:00:00Z", ...more });
const RUN = { jfrog_task_id: "demo-task" };
await stage("校验清单", B, { rows: ["not_uploaded"], pipeline: pub("publishing", "sealing") }, { title: "正在发布", text: /正在校验封版清单/, steps: "done done todo current", now: "jfrog" });
await stage("自动封版后", "DEMO-BATCH", { rows: ["not_uploaded"], pipeline: pub("publishing", "uploading", RUN) }, { title: "正在上传到 JFrog", steps: "done done todo current", now: "jfrog" });
await stage("预检转上传", B, { rows: ["not_uploaded"], pipeline: pub("publishing", "precheck") }, { title: "正在发布", prog: "" });
scene = { rows: ["not_uploaded"], task: "running", pipeline: pub("publishing", "uploading", RUN) };
await page.waitForTimeout(4500);
const moved = await read();
check(moved.title === "正在上传到 JFrog" && /50%/.test(moved.prog) && same(moved.primary, ["查看上传进度"]), "预检转上传 · 几秒内换成上传进度：" + JSON.stringify([moved.title, moved.prog, moved.primary]));

// 没有做成的原因要说到下一次操作为止；之后又上传过，旧原因就不再提。
const OFF = "已完成封版（管理员已关闭自动上传 JFrog）", OLD = "另有 1 个失败（可单独重试）";
await stage("关了自动上传", B, { rows: ["not_uploaded"], pipeline: pub("sealed", "done", { reason: OFF }) }, { title: "已封版，可以上传到 JFrog", text: /管理员已关闭自动上传 JFrog.*要上传请点/, primary: [UP] });
await stage("这次没做成", B, { rows: ["uploaded", "failed_retry"], task: "partial", pipeline: pub("needs_action", "done", { ...RUN, reason: OLD }) }, { text: /另有 1 个失败/ });
await stage("后来补传过", B, { rows: ["uploaded", "blocked"], task: "done", pipeline: pub("needs_action", "done", { jfrog_task_id: "older", reason: OLD }) }, { title: "1 个版本需要处理", text: /^(?![^]*另有 1 个失败)/ });
await page.route("**/api/publish/start", (r) => r.fulfill({ status: 409, json: { error: "DEMO 启动失败的原因" } }));
await stage("启动失败", B, { rows: ["not_uploaded"] }, { other: [ONE] });
await page.click("#btn-oneclick-publish");
await page.locator(".modal button", { hasText: ONE }).click();
await page.waitForTimeout(600);
check(/DEMO 启动失败的原因/.test((await read()).text), "启动失败 · 写出原因");
await page.evaluate(() => window.VRC.refreshLayerPage());
await page.waitForTimeout(600);
check(/DEMO 启动失败的原因/.test((await read()).text), "启动失败 · 页面自己刷新后原因还在");
check(!errors.length, "页面没有脚本错误" + (errors.length ? "：" + errors.join("；") : ""));

await browser.close();
console.log(failed ? "STRIP FAIL：" + failed + " 处" : "STRIP PASS");
process.exit(failed ? 1 : 0);
