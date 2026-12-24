// 把 介绍.md、使用手册.md 和截图合成平台“帮助”页的内容：未登录和登录后各一份网页片段、图片和 PDF。
// 用法: node docs/manual/tools/build.mjs <截图目录>
// 写到 internal/helpdoc/：网页文字和校验清单随仓提交；图片和 PDF 在 assets/ 下，不进仓库（门禁不允许
// 二进制文件），打包时放进来，编进 exe。
//
// 只有放在 <!-- 公开 --> 和 <!-- /公开 --> 之间的内容不登录就能看；没标的一律只给登录后的人看。
import { createHash } from "node:crypto";
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
const [shots] = process.argv.slice(2);
if (!shots) { console.error("用法: node build.mjs <截图目录>"); process.exit(2); }
let chromium;
try { ({ chromium } = await import("playwright")); if (!fs.existsSync(chromium.executablePath())) throw 0; }
catch { ({ chromium } = createRequire("/opt/node22/lib/node_modules/")("playwright")); }
const here = path.dirname(fileURLToPath(import.meta.url));
const out = path.join(here, "../../../internal/helpdoc");
const SOURCES = ["介绍.md", "使用手册.md"];
const texts = SOURCES.map(n => fs.readFileSync(path.join(here, "..", n), "utf8").replace(/\r\n/g, "\n"));
const OPEN = "<!-- 公开 -->", CLOSE = "<!-- /公开 -->";
const fail = msg => { console.error(msg); process.exit(1); };

const esc = s => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const inline = s => esc(s).replace(/`([^`]+)`/g, "<code>$1</code>").replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");

// 每一块带上是否公开。标题在公开区里、下面还有登录后内容时，标题两份都有。
const blocks = [];
for (const [i, src] of texts.entries()) {
  let open = false;
  for (const raw of src.split(/\n{2,}/)) {
    const b = raw.trim();
    if (!b) continue;
    if (b === OPEN || b === CLOSE) {
      if (open === (b === OPEN)) fail(`${SOURCES[i]}: 标记没有成对: ${b}`);
      open = b === OPEN;
    } else if (b.includes(OPEN) || b.includes(CLOSE)) fail(`${SOURCES[i]}: 标记要单独成段: ${b.slice(0, 40)}`);
    // 两份源文件各自的大标题：介绍的变成第一章，手册的不显示（页面和 PDF 有自己的标题）。
    else if (/^# /.test(b)) { if (i === 0) blocks.push({ text: "#" + b, open: true }); }
    else blocks.push({ text: b, open });
  }
  if (open) fail(`${SOURCES[i]}: 最后一个公开标记没有结束`);
}
const imageOf = b => (b.text.match(/^!\[(.+)\]\(([a-z0-9-]+)\)$/) || []).slice(1);
const publicImages = new Set(blocks.filter(b => b.open).map(b => imageOf(b)[1]).filter(Boolean));
const allImages = new Set(blocks.map(b => imageOf(b)[1]).filter(Boolean));
const missing = [...allImages].filter(n => !fs.existsSync(path.join(shots, n + ".png")));
if (missing.length) fail("缺截图: " + missing.join(", "));

const browser = await chromium.launch();
const conv = await browser.newPage();
const shrink = (name, width, type, quality) => conv.evaluate(async ([b64, width, type, quality]) => {
  const im = new Image(); im.src = "data:image/png;base64," + b64; await im.decode();
  const c = document.createElement("canvas"); c.width = Math.min(width, im.width); c.height = Math.round(im.height * c.width / im.width);
  const x = c.getContext("2d"); x.imageSmoothingQuality = "high"; x.drawImage(im, 0, 0, c.width, c.height);
  return { url: c.toDataURL(type, quality), w: c.width, h: c.height };
}, [fs.readFileSync(path.join(shots, name + ".png")).toString("base64"), width, type, quality]);

const web = {}, print = {};
for (const n of allImages) {
  web[n] = await shrink(n, 1600, "image/webp", 0.8);
  print[n] = await shrink(n, 1240, "image/jpeg", 0.78); // PDF 直接嵌 JPEG，WebP 会被还原成很大的位图
}

const cells = l => l.replace(/^\||\|$/g, "").split("|").map(c => inline(c.trim()));
function render(list, img) {
  let n = 0;
  const toc = [];
  const html = list.map(({ text: b }) => {
    const lines = b.split("\n");
    let m;
    if ((m = b.match(/^(#{2,3}) (.+)$/))) {
      const id = "s" + (++n), lv = m[1].length;
      if (lv === 2) toc.push([id, m[2]]);
      return `<h${lv} id="${id}">${inline(m[2])}</h${lv}>`;
    }
    if ((m = b.match(/^!\[(.+)\]\((.+)\)$/))) return `<figure>${img(m[2], esc(m[1]))}<figcaption>${esc(m[1])}</figcaption></figure>`;
    if (b[0] === "|") return `<div class="help-table"><table><thead><tr>${cells(lines[0]).map(c => `<th>${c}</th>`).join("")}</tr></thead><tbody>${lines.slice(2).map(l => `<tr>${cells(l).map(c => `<td>${c}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`;
    if (/^\d+\. /.test(b)) return `<ol>${lines.map(l => `<li>${inline(l.replace(/^\d+\. /, ""))}</li>`).join("")}</ol>`;
    if (/^- /.test(b)) return `<ul>${lines.map(l => `<li>${inline(l.slice(2))}</li>`).join("")}</ul>`;
    if (/^> /.test(b)) return `<aside>${inline(b.replace(/^> ?/gm, ""))}</aside>`;
    return `<p>${inline(b)}</p>`;
  }).join("\n");
  return { toc, html };
}

const css = `
:root{--ink:#10243e;--sub:#3f5b7d;--line:#cfe0f3;--tint:#eef5fd;--mark:#d92d20}
*{box-sizing:border-box}body{margin:0;color:var(--ink);font:10.5pt/1.65 "PingFang SC","Microsoft YaHei","Noto Sans SC",sans-serif;print-color-adjust:exact;-webkit-print-color-adjust:exact}
h1{font-size:24pt;line-height:1.25;margin:0 0 6mm}h2{font-size:16pt;margin:10mm 0 3mm;padding-top:4mm;border-top:1px solid var(--line)}h3{font-size:12pt;margin:7mm 0 2mm}h2,h3{break-after:avoid}p,ul,ol{margin:0 0 3.5mm}
nav{margin:0 0 8mm}nav a{display:block;color:var(--sub);text-decoration:none;padding:.5mm 0}
ol{list-style:none;padding:0;counter-reset:s}ol li{counter-increment:s;position:relative;padding-left:9mm;margin-bottom:2mm;break-inside:avoid}
ol li:before{content:counter(s);position:absolute;left:0;top:.6mm;width:5.6mm;height:5.6mm;border-radius:50%;background:var(--mark);color:#fff;font:700 8.5pt/5.6mm sans-serif;text-align:center}
ul{padding-left:6mm}figure{margin:3mm 0;break-inside:avoid}img{display:block;max-width:100%;max-height:82mm;border:1px solid var(--line);border-radius:8px}figcaption{font-size:9pt;color:var(--sub);margin-top:1mm}
table{border-collapse:collapse;width:100%;font-size:9.5pt;break-inside:avoid;margin:0 0 4mm}th,td{text-align:left;vertical-align:top;padding:2mm 3mm;border-bottom:1px solid var(--line)}th{background:var(--tint);white-space:nowrap}td:first-child{font-weight:600}tr{break-inside:avoid}
aside{background:var(--tint);border-radius:8px;padding:3mm 4mm;margin:0 0 4mm;break-inside:avoid}code{background:var(--tint);border-radius:4px;padding:0 4px}`;

for (const [dir, title, list, names] of [
  ["public", "版本中转站使用说明", blocks.filter(b => b.open), publicImages],
  ["member", "版本中转站使用说明（登录用户）", blocks, new Set([...allImages].filter(n => !publicImages.has(n)))],
]) {
  const to = path.join(out, "assets", dir), text = path.join(out, dir);
  fs.rmSync(to, { recursive: true, force: true });
  for (const d of [to, text]) fs.mkdirSync(d, { recursive: true });
  for (const n of names) fs.writeFileSync(path.join(to, n + ".webp"), Buffer.from(web[n].url.split(",")[1], "base64"));
  const page = render(list, (n, alt) => `<img src="/help/${publicImages.has(n) ? "public" : "member"}/${n}.webp" alt="${alt}" width="${web[n].w}" height="${web[n].h}" loading="lazy" decoding="async">`);
  fs.writeFileSync(path.join(text, "page.html"), `<nav class="help-toc" aria-label="目录">${page.toc.map(([i, t]) => `<a href="#${i}">${esc(t)}</a>`).join("")}</nav>\n<article class="help-doc">\n${page.html}\n</article>\n`);
  const pdf = render(list, (n, alt) => `<img src="${print[n].url}" alt="${alt}">`);
  const p = await browser.newPage();
  await p.setContent(`<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><title>${esc(title)}</title><style>${css}</style></head><body><h1>${esc(title)}</h1><nav>${pdf.toc.map(([i, t]) => `<a href="#${i}">${esc(t)}</a>`).join("")}</nav><main>${pdf.html}</main></body></html>`, { waitUntil: "load" });
  await p.pdf({ path: path.join(to, "guide.pdf"), format: "A4", margin: { top: "16mm", bottom: "18mm", left: "15mm", right: "15mm" }, printBackground: true, outline: true, tagged: true, displayHeaderFooter: true, headerTemplate: "<span></span>", footerTemplate: '<div style="width:100%;text-align:center;font-size:8pt;color:#3f5b7d"><span class="pageNumber"></span> / <span class="totalPages"></span></div>' });
  await p.close();
}
await browser.close();
// 测试拿它核对：改了文字没重新生成就红。
const sum = createHash("sha256");
for (const t of texts) sum.update(t);
fs.writeFileSync(path.join(out, "source.sha256"), sum.digest("hex") + "\n");
const assets = ["member", "public"].flatMap(d => fs.readdirSync(path.join(out, "assets", d)).sort().map(f => [`${d}/${f}`, fs.readFileSync(path.join(out, "assets", d, f))]));
fs.writeFileSync(path.join(out, "assets.sha256"), assets.map(([n, b]) => `${createHash("sha256").update(b).digest("hex")}  ${n}\n`).join(""));
const size = assets.reduce((a, [, b]) => a + b.length, 0);
console.log(`已生成 internal/helpdoc，共 ${(size / 1048576).toFixed(1)} MB`);
