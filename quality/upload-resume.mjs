// 上传队列在断网、暂停、刷新下的行为，和「完成并发布」只推勾选的版本。
// 用真浏览器和真服务：断网用浏览器的离线开关，落盘内容逐个比对 SHA-256。
// 用法：BASE_URL=… SMOKE_USER=… SMOKE_PASS=… node quality/upload-resume.mjs
// 需要 browser-smoke.mjs 先跑过（它会封版 DEMO-BATCH2）。
import { chromium } from "playwright";
import { createHash, randomBytes } from "node:crypto";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const enc = (rel) => rel.split("/").map(encodeURIComponent).join("/");
const SEALED = "DEMO-PROJ/DEMO-BATCH2/正式版本";
const RUN = String(Date.now() % 1e6);
const OPEN = "DEMO-PROJ/DEMO-UPLOAD" + RUN; // 每次自己建一个没封版的批次，最后会真的封版
const DIR = OPEN + "/正式版本/DEMO-G-APP_V01.1Y_B99." + RUN;
const MB = 1024 * 1024;
let failed = 0;
const check = (ok, what) => { console.log((ok ? "PASS " : "FAIL ") + what); if (!ok) failed++; };
const sha = (b) => createHash("sha256").update(b).digest("hex");

const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL });
const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
const page = await ctx.newPage();
page.setDefaultTimeout(15000);
page.on("dialog", (d) => d.accept());
await page.goto(base + "/login");
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([page.waitForURL((u) => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);

const api = (url, body) => page.evaluate(async ([u, b]) => {
  const r = await fetch(u, { method: "POST", headers: { "Content-Type": "application/json", "X-CSRF-Token": window.__VR__.csrf }, body: JSON.stringify(b) });
  return { status: r.status, body: await r.json().catch(() => null) };
}, [url, body]);
const row = (name) => page.evaluate((n) => {
  const r = [...document.querySelectorAll("#upload-drawer .qitem")].find((e) => e.textContent.includes(n));
  return r ? r.innerText.replace(/\s+/g, " ") : "";
}, name);
// 等到这一行出现 re；超时返回空串，后面的 check 就会失败。
async function until(name, re, ms = 40000) {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    const t = await row(name);
    if (re.test(t)) return t;
    await page.waitForTimeout(50);
  }
  return "";
}
const act = (name, a) => page.evaluate(([n, x]) => {
  [...document.querySelectorAll("#upload-drawer .qitem")].find((e) => e.textContent.includes(n)).querySelector(`[data-q-act="${x}"]`)?.click();
}, [name, a]);
const landed = async (name) => {
  const r = await ctx.request.get(base + "/dl/" + enc(DIR + "/" + name));
  return r.status() === 200 ? sha(await r.body()) : "HTTP " + r.status();
};
const files = {};
const add = (name, mb) => {
  files[name] = randomBytes(mb * MB);
  return page.setInputFiles("#file-input", { name, mimeType: "application/octet-stream", buffer: files[name] });
};
const cdp = await ctx.newCDPSession(page);
await cdp.send("Network.enable");
const slow = (offline) => cdp.send("Network.emulateNetworkConditions", { offline, latency: 5, downloadThroughput: -1, uploadThroughput: 8 * MB });
let chunks = [];
page.on("request", (r) => { const m = /\/api\/upload\/chunk\?.*index=(\d+)/.exec(r.url()); if (m) chunks.push(+m[1]); });
const same = async (name, what) => check((await landed(name)) === sha(files[name]), what + "：落盘内容一致");

await page.goto(base + "/browse/" + enc(SEALED));
for (const p of [OPEN, OPEN + "/正式版本"]) await api("/api/mkdir", { path: p }); // 已存在就报冲突，忽略
const made = await api("/api/mkdir", { path: DIR });
if (made.status !== 200) throw new Error("新建版本文件夹失败：" + JSON.stringify(made));
await page.goto(base + "/browse/" + enc(DIR));
await slow(false);

// 1 断网直到失败，没恢复就点一次重试，恢复后再点：接着传，不从头来。
await add("a.bin", 40);
await until("a.bin", /已传 1\d/);
await slow(true);
let t = await until("a.bin", /失败/);
check(/保留/.test(t), "断网失败后说明已传部分还在");
await act("a.bin", "retry");
t = await until("a.bin", /失败/);
check(/网络中断/.test(t) && /保留/.test(t), "断网时点重试，仍保留已传部分：" + t);
await slow(false);
chunks = [];
await act("a.bin", "retry");
check(/已完成/.test(await until("a.bin", /已完成/)), "恢复后重试传完");
check(chunks.length > 0 && !chunks.includes(0), "第 0 块没有重传，只补发 " + chunks.join("、"));
await same("a.bin", "断网重试");

// 2 暂停时断网失败，再重试不能卡住。
// 点暂停时一定要有一块正在发，否则没有东西会失败，文件只是停在“已暂停”。所以先扣住一块。
let passed = 0, holding = null;
const held = new Promise((ok) => { holding = ok; });
let down = false;
await page.route("**/api/upload/chunk?*", (r) => {
  if (down) return r.abort("internetdisconnected");
  if (passed++ < 1) return r.continue();
  holding();
  return new Promise((ok) => { const w = setInterval(() => { if (down) { clearInterval(w); ok(r.abort("internetdisconnected")); } }, 20); });
});
await add("b.bin", 32);
await until("b.bin", /已传 [1-9]/);
await held;
await page.click("#ud-pause");
down = true; // 正在发的那块会一直重试到放弃，暂停只管还没发的块
await slow(true);
await until("b.bin", /失败/);
check(/失败/.test(await row("b.bin")), "暂停期间断网，标为失败");
await page.unroute("**/api/upload/chunk?*");
await slow(false);
await act("b.bin", "retry");
check(/已完成/.test(await until("b.bin", /已完成/)), "暂停后失败的文件，重试能传完");
await same("b.bin", "暂停后重试");

// 3 全部传完、等校验时断网：不重传。
let cut = true;
await page.route("**/api/upload/complete", (r) => (cut ? r.abort("connectionreset") : r.continue()));
await add("c.bin", 24);
t = await until("c.bin", /失败/);
check(/保留/.test(t), "校验时断网，已传部分还在");
cut = false;
chunks = [];
await act("c.bin", "retry");
check(/已完成/.test(await until("c.bin", /已完成/)), "校验时断网后重试成功");
check(chunks.length === 0, "一块都没有重传");
await same("c.bin", "校验时断网");

// 4 已经落位，只是应答丢了：不问「是否替换」。
let lose = true;
await page.unroute("**/api/upload/complete");
await page.route("**/api/upload/complete", async (r) => {
  if (!lose) return r.continue();
  lose = false;
  await r.fetch();
  return r.abort("connectionreset");
});
await add("d.bin", 9);
t = await until("d.bin", /已完成|失败|待确认/);
check(/已完成/.test(t), "应答丢失后仍显示已完成：" + t);
await same("d.bin", "应答丢失");
await page.unroute("**/api/upload/complete");

// 5 移出失败的文件：会话和占的空间都放掉。
await add("e.bin", 24);
await until("e.bin", /已传 [1-9]/);
await slow(true);
await until("e.bin", /失败/);
await slow(false);
await act("e.bin", "remove");
await page.waitForTimeout(800);
check((await api("/api/upload/unfinished", {})).body.count === 0, "移出后没有留下会话");
check((await api("/api/space/status", {})).body.reserved === 0, "移出后没有占着空间");

// 5b 磁盘满（507）：已传的部分本身就占着盘，会话和预留要马上放掉，不等用户移出。
await page.route("**/api/upload/chunk?**", (r) => (/index=2/.test(r.request().url())
  ? r.fulfill({ status: 507, json: { error: "磁盘空间不足（含安全余量）", code: "disk_insufficient" } }) : r.continue()));
await add("g.bin", 32);
t = await until("g.bin", /失败/);
await page.waitForTimeout(800);
check(t && !/保留/.test(t), "磁盘满时不说已传部分还在：" + t);
check((await api("/api/upload/unfinished", {})).body.count === 0 && (await api("/api/space/status", {})).body.reserved === 0, "磁盘满时会话和预留空间都放掉了");
await page.unroute("**/api/upload/chunk?**");
await act("g.bin", "remove");

// 6 刷新后续传，第一次查询就断网：记录不丢，重试接着传。
await add("f.bin", 40);
await until("f.bin", /已传 1\d/);
await page.reload();
await slow(false);
await page.click("#unfinished-pill");
await page.waitForSelector("[data-unf-resume]");
let dead = true;
await page.route("**/api/upload/status", (r) => (dead ? r.abort("connectionreset") : r.continue()));
const [fc] = await Promise.all([page.waitForEvent("filechooser"), page.click("[data-unf-resume]")]);
await fc.setFiles({ name: "f.bin", mimeType: "application/octet-stream", buffer: files["f.bin"] });
t = await until("f.bin", /失败/);
check(/保留/.test(t), "续传时断网，记录还在");
dead = false;
chunks = [];
await act("f.bin", "retry");
check(/已完成/.test(await until("f.bin", /已完成/)), "再次重试后续传完成");
check(!chunks.includes(0), "续传没有重发第 0 块");
await same("f.bin", "续传");
check((await api("/api/space/status", {})).body.reserved === 0, "全部结束后没有占着空间");

// 7 「完成并发布」只推勾选的版本，一个没勾不能点。
let sent = null;
await page.route("**/api/publish/start", (r) => { sent = r.request().postDataJSON(); return r.fulfill({ json: { ok: true } }); });
await page.goto(base + "/browse/" + enc(SEALED));
await page.waitForSelector("#jfrog-detail input.vf-pick:not(:disabled)", { state: "attached" });
const all = await page.$$eval("#jfrog-detail input.vf-pick:not(:disabled)", (l) => l.map((e) => e.value));
check(all.length >= 2, "已封版的样例层有 " + all.length + " 个可勾选的版本");
const tick = (name, on) => page.evaluate(([n, v]) => {
  const e = [...document.querySelectorAll("#jfrog-detail input.vf-pick")].find((x) => x.value === n);
  if (e.checked !== v) e.click();
}, [name, on]);
await tick(all[0], false);
await page.click("#btn-oneclick-publish");
const dlg = await page.locator('[role="alertdialog"]').innerText();
check(dlg.includes(String(all.length - 1)) && dlg.includes("只含勾选的版本"), "确认框写明推几个");
await page.locator('[role="alertdialog"] button', { hasText: "完成并发布" }).click();
await page.waitForTimeout(500);
check(sent && JSON.stringify([...(sent.folders || [])].sort()) === JSON.stringify(all.slice(1).sort()), "只发出勾选的版本：" + JSON.stringify(sent));
for (const n of all) await tick(n, false);
check((await page.getAttribute("#btn-oneclick-publish", "aria-disabled")) === "true", "一个没勾时不能点");

// 没封版时推整层，但只推确认框里列出的那些：确认期间别人新放进来的不会被带上。
// 空文件夹和名字不合法的不能进名单：后端碰到一个就整个拒绝，层却已经封上了。
const LAYER = OPEN + "/正式版本";
const good = DIR.slice(LAYER.length + 1);
const bad = [good + ".EMPTY", good + ".BAD(1)"];
for (const n of bad) await api("/api/mkdir", { path: LAYER + "/" + n });
await page.goto(base + "/browse/" + enc(LAYER + "/" + bad[1]));
await page.setInputFiles("#file-input", { name: "x.bin", mimeType: "application/octet-stream", buffer: Buffer.from("x") });
await until("x.bin", /已完成/);
sent = null;
await page.goto(base + "/browse/" + enc(LAYER));
await page.waitForSelector("#btn-oneclick-publish:not([aria-disabled])");
await page.waitForSelector(`#jfrog-detail .vf-card[data-folder="${bad[0]}"]`);
await page.waitForTimeout(800);
await page.click("#btn-oneclick-publish");
const skip = await page.locator('[role="alertdialog"]').innerText();
check(bad.every((n) => skip.includes(n)) && skip.includes("不上传"), "没封版时，确认框写明哪些不上传");
await page.locator('[role="alertdialog"] button', { hasText: "完成并发布" }).click();
await page.waitForTimeout(500);
const got = (sent && sent.folders) || [];
check(got.includes(good) && !bad.some((n) => got.includes(n)), "没封版时也带上确认过的名单，不含空的和不合法的：" + JSON.stringify(sent));

// 真发一次：有空文件夹的层能封版，也不会被整个拒绝。
await page.unroute("**/api/publish/start");
const real = await api("/api/publish/start", sent);
let line = null;
for (let i = 0; i < 40 && (!line || line.state === "publishing"); i++) {
  await page.waitForTimeout(500);
  line = (await api("/api/publish/status", { path: LAYER })).body.pipeline;
}
check(real.status === 200 && line && !/拒绝发起上传|不能上传/.test(JSON.stringify(line)), "真发布时没有因为空文件夹被整个拒绝：" + JSON.stringify(line && [line.state, line.reason]));

// 只有空文件夹的层不能点。
await api("/api/mkdir", { path: OPEN + "/功能版本" });
await api("/api/mkdir", { path: OPEN + "/功能版本/" + good });
await page.goto(base + "/browse/" + enc(OPEN + "/功能版本"));
await page.waitForSelector("#jfrog-detail .vf-card");
await page.waitForTimeout(800);
check((await page.getAttribute("#btn-oneclick-publish", "aria-disabled")) === "true", "全是空文件夹时不能点");

await browser.close();
console.log(failed ? "UPLOAD FAIL：" + failed + " 处" : "UPLOAD PASS");
process.exit(failed ? 1 : 0);
