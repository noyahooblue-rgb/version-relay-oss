// 把 使用手册.md 和截图合成单文件网页与 PDF（离线可用，不引用外部资源）。
// 用法: node docs/manual/tools/build.mjs <截图目录> <输出目录>
import { createRequire } from "node:module";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
const [shots, out] = process.argv.slice(2);
if (!shots || !out) { console.error("用法: node build.mjs <截图目录> <输出目录>"); process.exit(2); }
let chromium;
try { ({ chromium } = await import("playwright")); if (!fs.existsSync(chromium.executablePath())) throw 0; }
catch { ({ chromium } = createRequire("/opt/node22/lib/node_modules/")("playwright")); }
const here = path.dirname(fileURLToPath(import.meta.url));
const src = fs.readFileSync(path.join(here, "..", "使用手册.md"), "utf8").replace(/\r\n/g, "\n");
const esc = s => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&quot;");
const inline = s => esc(s).replace(/`([^`]+)`/g, "<code>$1</code>").replace(/\*\*([^*]+)\*\*/g, "<b>$1</b>");
const missing = [], toc = [];
const browser = await chromium.launch();
const conv = await browser.newPage();
// 用浏览器把 PNG 压成 WebP，单文件手册能小到方便转发。
const webp = file => conv.evaluate(async b64 => {
  const im = new Image(); im.src = "data:image/png;base64," + b64; await im.decode();
  const c = document.createElement("canvas"); c.width = Math.min(1920, im.width); c.height = Math.round(im.height * c.width / im.width);
  const x = c.getContext("2d"); x.imageSmoothingQuality = "high"; x.drawImage(im, 0, 0, c.width, c.height);
  return c.toDataURL("image/webp", 0.9);
}, fs.readFileSync(file).toString("base64"));
const images = {};
for (const [, name] of src.matchAll(/^!\[.+\]\((.+)\)$/gm)) {
  const f = path.join(shots, name + ".png");
  if (fs.existsSync(f)) images[name] = await webp(f); else missing.push(name);
}
if (missing.length) { console.error("缺截图: " + missing.join(", ")); await browser.close(); process.exit(1); }
let n = 0, title = "";
const cells = l => l.replace(/^\||\|$/g, "").split("|").map(c => inline(c.trim()));
const html = src.split(/\n{2,}/).map(raw => {
  const b = raw.trim(), lines = b.split("\n");
  let m;
  if (!b) return "";
  if ((m = b.match(/^(#{1,3}) (.+)$/))) {
    if (m[1].length === 1) { title = m[2]; return ""; }
    const id = "s" + (++n);
    if (m[1].length === 2) toc.push([id, m[2]]);
    return `<h${m[1].length} id="${id}">${inline(m[2])}</h${m[1].length}>`;
  }
  if ((m = b.match(/^!\[(.+)\]\((.+)\)$/))) {
    return `<figure><img alt="${esc(m[1])}" src="${images[m[2]]}"><figcaption>${esc(m[1])}</figcaption></figure>`;
  }
  if (b[0] === "|") return `<div class="t"><table><thead><tr>${cells(lines[0]).map(c => `<th>${c}</th>`).join("")}</tr></thead><tbody>${lines.slice(2).map(l => `<tr>${cells(l).map(c => `<td>${c}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`;
  if (/^\d+\. /.test(b)) return `<ol>${lines.map(l => `<li>${inline(l.replace(/^\d+\. /, ""))}</li>`).join("")}</ol>`;
  if (/^- /.test(b)) return `<ul>${lines.map(l => `<li>${inline(l.slice(2))}</li>`).join("")}</ul>`;
  if (/^> /.test(b)) return `<aside>${inline(b.replace(/^> ?/gm, ""))}</aside>`;
  return `<p>${inline(b)}</p>`;
}).join("\n");
const css = `
:root{--ink:#10243e;--sub:#3f5b7d;--blue:#0062d6;--line:#cfe0f3;--tint:#eef5fd;--mark:#d92d20}
*{box-sizing:border-box}body{margin:0;color:var(--ink);background:#fff;font:16px/1.75 -apple-system,"PingFang SC","Microsoft YaHei","Noto Sans SC",sans-serif}
.wrap{max-width:1200px;margin:0 auto;display:grid;grid-template-columns:230px minmax(0,1fr);gap:48px;padding:28px 24px 96px}
nav{position:sticky;top:24px;align-self:start;font-size:14px}nav b{display:block;margin-bottom:8px}nav a{display:block;padding:5px 0;color:var(--sub);text-decoration:none}nav a:hover{color:var(--blue)}
header{max-width:1200px;margin:0 auto;padding:40px 24px 0}h1{font-size:34px;line-height:1.25;margin:0}main>h2:first-of-type{margin-top:32px}h2{font-size:25px;line-height:1.35;margin:64px 0 12px;padding-top:20px;border-top:1px solid var(--line)}h3{font-size:18px;margin:36px 0 8px}
h2,h3{break-after:avoid;scroll-margin-top:12px}p,ul,ol{margin:0 0 14px}
ol{list-style:none;padding:0;counter-reset:s}ol li{counter-increment:s;position:relative;padding-left:34px;margin-bottom:8px;break-inside:avoid}
ol li:before{content:counter(s);position:absolute;left:0;top:3px;width:22px;height:22px;border-radius:50%;background:var(--mark);color:#fff;font:700 13px/22px sans-serif;text-align:center}
ul{padding-left:22px}figure{margin:18px 0 16px;break-inside:avoid}img{display:block;max-width:100%;max-height:200mm;border:1px solid var(--line);border-radius:10px}figcaption{font-size:13px;color:var(--sub);margin-top:6px}
.t{overflow-x:auto;margin:0 0 18px}table{border-collapse:collapse;width:100%;font-size:15px}th,td{text-align:left;vertical-align:top;padding:9px 12px;border-bottom:1px solid var(--line)}th{background:var(--tint);white-space:nowrap}td:first-child{font-weight:600}tr{break-inside:avoid}
aside{background:var(--tint);border-radius:10px;padding:12px 16px;margin:0 0 18px;break-inside:avoid}code{background:var(--tint);border-radius:5px;padding:1px 6px;font-size:.92em}
@media(max-width:820px){header{padding:24px 16px 0}.wrap{display:block;padding:20px 16px 64px}nav{position:static;margin-bottom:28px}h1{font-size:28px}}
@media print{header{padding:0 0 6mm;max-width:none}figure{margin:3mm 0}img{max-height:82mm}table{break-inside:avoid}figcaption{margin-top:1mm}body{font-size:10.5pt;line-height:1.65;print-color-adjust:exact;-webkit-print-color-adjust:exact}.wrap{display:block;max-width:none;padding:0}nav{position:static;margin:0 0 10mm}h1{font-size:24pt}h2{font-size:16pt;margin-top:10mm}h3{font-size:12pt;margin-top:7mm}table{font-size:9.5pt}.t{overflow:visible}}`;
const doc = `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>${esc(title)}</title><style>${css}</style></head><body><header><h1>${esc(title)}</h1></header><div class="wrap"><nav><b>目录</b>${toc.map(([i, t]) => `<a href="#${i}">${esc(t)}</a>`).join("")}</nav><main>${html}\n</main></div></body></html>`;
fs.mkdirSync(out, { recursive: true });
const file = path.join(out, title + ".html");
fs.writeFileSync(file, doc);
const p = await browser.newPage();
await p.setContent(doc, { waitUntil: "load" });
await p.pdf({ path: path.join(out, title + ".pdf"), format: "A4", margin: { top: "16mm", bottom: "18mm", left: "15mm", right: "15mm" }, printBackground: true, outline: true, tagged: true, displayHeaderFooter: true, headerTemplate: "<span></span>", footerTemplate: '<div style="width:100%;text-align:center;font-size:8pt;color:#3f5b7d"><span class="pageNumber"></span> / <span class="totalPages"></span></div>' });
await browser.close();
console.log("已生成", out);
