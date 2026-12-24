// 界面一致性检查（docs/design-system.md §8）：用真浏览器量，不靠肉眼。
// 查的都是 rc7 现场出过、又反复回来的问题：浏览器自带的方框、框里套框、弹框半透明发糊、
// 标题贴边、表头和内容错位、各页标题高低不一、手机上横向溢出、文件名被截断。
// 先造长名字的数据：python3 quality/real-names-seed.py <存储根目录>
// 用法：BASE_URL=http://127.0.0.1:18099 SMOKE_USER=… SMOKE_PASS=… node quality/ui-consistency.mjs
import { chromium } from "playwright";

const base = process.env.BASE_URL || "http://127.0.0.1:18099";
const enc = (rel) => "/browse/" + (rel ? rel.split("/").map(encodeURIComponent).join("/") + "/" : "");
const LAYER = "DEMO-PROJ/DEMO-BATCH/正式版本";
const VER = LAYER + "/DEMO-G-APP_V01.1Y_B44.02";
const LONG_VER = "DEMO-NAMES/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.09";
const pages = {
  版本库: enc(""), 项目: enc("DEMO-PROJ"), 批次: enc("DEMO-PROJ/DEMO-BATCH"), 发布页: enc(LAYER), 版本文件夹: enc(VER), 子目录: enc(VER + "/docs"), 长名字的版本: enc(LONG_VER),
  比对: "/diff", 共享区: "/share", 帮助: "/help", 空间管理: "/settings/space", 版本管理员: "/admin/users", 审计日志: "/admin/audit",
  JFrog路径: "/settings/jfrog", 开放范围: "/settings/access", 版本命名规则: "/settings/naming",
};
const errors = [];
const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL });
const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
page.setDefaultTimeout(8000);

await page.goto(base + "/login");
await page.fill('input[name="username"]', process.env.SMOKE_USER || "");
await page.fill('input[name="password"]', process.env.SMOKE_PASS || "");
await Promise.all([page.waitForURL((u) => !u.pathname.startsWith("/login")), page.click('button[type="submit"]')]);

// 子目录页需要一个真实的子目录；已存在时接口报冲突，忽略。
await page.goto(base + enc(VER));
await page.evaluate(async (path) => {
  await fetch("/api/mkdir", {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": window.__VR__.csrf },
    body: JSON.stringify({ path }),
  });
}, VER + "/docs");

// 在页面里量，返回问题列表。
const measure = () => {
  const bad = [];
  const seen = (e) => e.getClientRects().length > 0 && getComputedStyle(e).visibility !== "hidden" && getComputedStyle(e).opacity !== "0";
  const name = (e) => e.tagName.toLowerCase() + (e.id ? "#" + e.id : e.className ? "." + String(e.className).split(" ")[0] : "");
  for (const e of document.querySelectorAll("input, textarea, select, button")) {
    if (!seen(e) || e.type === "hidden") continue;
    const c = getComputedStyle(e);
    if (/inset|outset/.test(c.borderTopStyle)) bad.push("浏览器自带的方框：" + name(e));
    if (/checkbox|radio/.test(e.type) && c.appearance !== "none") bad.push("浏览器自带的勾选框：" + name(e));
    if (e.type === "file" && e.getBoundingClientRect().width > 2) bad.push("浏览器自带的选文件按钮：" + name(e));
    const field = e.closest(".field");
    if (field && e.tagName !== "BUTTON" && (parseFloat(c.borderTopWidth) > 0 || c.boxShadow !== "none")) bad.push("框里套框：" + name(e));
  }
  for (const h of document.querySelectorAll("main h1, main h2, main h3")) {
    if (!seen(h) || h.getBoundingClientRect().width < 4) continue;
    const box = h.closest(".card, article, section");
    if (!box) continue;
    const c = getComputedStyle(box);
    const framed = c.boxShadow !== "none" || parseFloat(c.borderTopWidth) > 0 ||
      (c.backgroundColor !== "rgba(0, 0, 0, 0)" && c.backgroundColor !== getComputedStyle(document.body).backgroundColor);
    const gap = h.getBoundingClientRect().left - box.getBoundingClientRect().left;
    if (framed && gap < 12) bad.push("标题贴边（" + Math.round(gap) + "px）：" + h.textContent.trim());
  }
  for (const t of document.querySelectorAll("main table")) {
    if (!seen(t)) continue;
    const row = t.querySelector("tbody tr");
    if (!row) continue;
    [...t.querySelectorAll("thead th")].forEach((th, i) => {
      const td = row.children[i];
      if (!td || !seen(th) || !seen(td) || row.children.length !== th.parentNode.children.length) return;
      const d = Math.abs(th.getBoundingClientRect().left - td.getBoundingClientRect().left);
      if (d > 2) bad.push("表头和内容错开 " + Math.round(d) + "px：" + name(t) + " 第 " + (i + 1) + " 列");
    });
  }
  // 文件名、版本名、路径要换行显示全；说明文字可以截断。
  for (const e of document.querySelectorAll("body *")) {
    if (!e.firstChild || !seen(e) || e.scrollWidth <= e.clientWidth + 1 || getComputedStyle(e).textOverflow !== "ellipsis") continue;
    const t = e.textContent.trim();
    if (/\.[A-Za-z0-9]{1,5}$|\/|_V\d|\w[-_]\w+[-_]\w/.test(t)) bad.push("名字被截断：" + name(e) + " " + t.slice(0, 40));
  }
  const over = document.documentElement.scrollWidth - window.innerWidth;
  if (over > 0) bad.push("横向溢出 " + over + "px");
  return bad;
};
const report = (where, list) => list.forEach((b) => errors.push(where + "：" + b));

for (const width of [1280, 390]) {
  await page.setViewportSize({ width, height: width === 390 ? 844 : 900 });
  const tops = {};
  for (const [name, path] of Object.entries(pages)) {
    const r = await page.goto(base + path, { waitUntil: "load" });
    if (!r || r.status() >= 400) { errors.push(name + "：HTTP " + (r ? r.status() : "ERR")); continue; }
    await page.waitForTimeout(700);
    report(name + " " + width, await page.evaluate(measure));
    tops[name] = await page.evaluate(() => Math.round(document.querySelector("main h1").getBoundingClientRect().top + window.scrollY));
  }
  const ys = Object.values(tops);
  if (Math.max(...ys) - Math.min(...ys) > 2) errors.push("各页标题高低不一（" + width + "）：" + JSON.stringify(tops));
}

// 弹框：不透明、不模糊、里面没有第二层框。只打开、量、按 Esc，不提交。
await page.setViewportSize({ width: 1280, height: 900 });
const dialogs = {
  "删除版本（带原因输入）": [enc(LAYER), ["#jfrog-detail .btn-del"], ".modal"],
  封版: [enc(LAYER), ["#btn-seal"], ".modal"],
  修改密码: [enc(""), ["#user-chip", "#menu-password"], ".modal"],
  新增版本管理员: ["/admin/users", ["#btn-new-user"], ".sheet.is-open"],
  "包内浏览（长名字）": [enc(LONG_VER), ['button:has-text("包内浏览")'], ".pkg-modal"],
  包内浏览: [enc(VER), ['button:has-text("包内浏览")'], ".pkg-modal"],
};
for (const [name, [path, clicks, sel]] of Object.entries(dialogs)) {
  try {
    await page.goto(base + path, { waitUntil: "load" });
    await page.waitForTimeout(900);
    for (const c of clicks) await page.locator(c).first().click();
    const box = page.locator(sel).first();
    await box.waitFor({ state: "visible" });
    await page.waitForTimeout(600);
    const o = await box.evaluate((e) => {
      const c = getComputedStyle(e);
      const m = /rgba\(.*, ([\d.]+)\)/.exec(c.backgroundColor);
      return { alpha: m ? +m[1] : 1, blur: c.backdropFilter || "none" };
    });
    if (o.alpha < 1) errors.push("弹框「" + name + "」：背景半透明（" + o.alpha + "），文字会发糊");
    if (o.blur !== "none") errors.push("弹框「" + name + "」：有背景模糊 " + o.blur);
    report("弹框「" + name + "」", await page.evaluate(measure));
    await page.keyboard.press("Escape");
  } catch (e) {
    errors.push("弹框「" + name + "」打不开：" + String(e).split("\n")[0]);
  }
}
await browser.close();
if (errors.length) { console.error("UI FAIL（" + errors.length + "）\n" + [...new Set(errors)].join("\n")); process.exit(1); }
console.log("UI PASS：" + Object.keys(pages).length + " 页 × 2 种宽度，" + Object.keys(dialogs).length + " 个弹框");
