// DEPRECATED (redesign v2): no longer loaded by any page; /admin/audit now
// runs web/static/dist/audit.js built from web/src/audit. Kept temporarily
// for compatibility with any static tests reading web/static/audit.js.

// audit.js — 审计日志 page (contract §8; 0.8.2 UI batch, group 1).
//
// Read-only viewer over ONE data interface:
// POST /api/admin/audit/list (system administrator).
//
//   - Window (S8-2): the default is the server's — nothing sent =
//     the last 7 days. The quick ranges send from + to (now − N
//     days, now); 「自定义」 sends what the two fields hold (an
//     empty 「结束时间」 = now on the server). The page never checks
//     the 90-day cap itself: audit_range_too_long comes back as a
//     400 whose `error` + `detail` are shown verbatim, like every
//     other refusal (bad_request, illegal time …).
//   - Filters: user (login or display name) / action / object,
//     substring, sent only when non-empty.
//   - Paging: 100 rows a page from the server; total / page /
//     page_size / truncated drive the pager (「下一页」 only while
//     truncated). Paging re-sends the APPLIED query, never the
//     half-edited form.
//   - Rows are newest-first as served. Every field is rendered with
//     textContent (log data never becomes markup); a legacy line
//     (`legacy: true`) shows its `raw` text with a 「旧格式」 badge.
//   - 401 / 403 never leave a blank page: the table says why.
// Errors branch on the envelope code / status (§0.2), never on text.
(function () {
  "use strict";
  var C = window.VRC || (window.VRC = {});
  var form = document.getElementById("aud-form");
  var rowsEl = document.getElementById("aud-rows");
  if (!form || !rowsEl) return;
  var tableEl = document.getElementById("aud-table");
  var msgEl = document.getElementById("aud-msg");
  var sumEl = document.getElementById("aud-sum");
  var pager = document.getElementById("aud-pager");
  var pageEl = document.getElementById("aud-page");
  var prevBtn = document.getElementById("aud-prev");
  var nextBtn = document.getElementById("aud-next");
  var goBtn = document.getElementById("aud-go");
  var fromIn = document.getElementById("aud-from");
  var toIn = document.getElementById("aud-to");
  var userIn = document.getElementById("aud-user");
  var actionIn = document.getElementById("aud-action");
  var objectIn = document.getElementById("aud-object");
  var DAY = 86400000;

  var applied = null;   // the query the table shows (paging re-sends it)
  var pageNow = 1;
  var seq = 0;

  // ---------- query from the form ----------
  function quick() {
    var r = form.querySelector('input[name="aud-quick"]:checked');
    return r ? r.value : "7";
  }
  function setQuick(v) {
    var r = form.querySelector('input[name="aud-quick"][value="' + v + '"]');
    if (r) r.checked = true;
  }
  // datetime-local (local wall time, no zone) → RFC3339 UTC.
  function rfc3339(d) { return d.toISOString().replace(/\.\d{3}Z$/, "Z"); }
  function fromLocal(v) {
    if (!v) return "";
    var d = new Date(v);
    return isNaN(d.getTime()) ? "" : rfc3339(d);
  }
  function readQuery() {
    var q = {};
    var k = quick();
    if (k === "custom") {
      var f = fromLocal(fromIn.value), t = fromLocal(toIn.value);
      if (fromIn.value && !f) return { bad: "开始时间不是有效的日期时间" };
      if (toIn.value && !t) return { bad: "结束时间不是有效的日期时间" };
      if (f) q.from = f;
      if (t) q.to = t;
    } else if (k !== "7") {
      var now = new Date();
      q.from = rfc3339(new Date(now.getTime() - Number(k) * DAY));
      q.to = rfc3339(now);
    }
    [["user", userIn], ["action", actionIn], ["object", objectIn]].forEach(function (p) {
      var v = p[1].value.trim();
      if (v) q[p[0]] = v;
    });
    return q;
  }
  function rangeText(q) {
    if (!q.from && !q.to) return "最近 7 天";
    var a = q.from ? C.fmtTime(q.from) : "（结束前 7 天）";
    var b = q.to ? C.fmtTime(q.to) : "现在";
    return a + " — " + b;
  }

  // ---------- rendering (textContent only) ----------
  function el(tag, cls, text) {
    var n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined) n.textContent = text;
    return n;
  }
  // `label` is the column name, shown before the value only on
  // narrow screens where the header row is hidden (audit.css).
  function cell(cls, text, label) {
    var c = el("span", "aud-c " + cls, text === "" || text == null ? "—" : String(text));
    c.setAttribute("role", "cell");
    if (label) c.setAttribute("data-l", label);
    return c;
  }
  function whoCell(e) {
    var c = el("span", "aud-c aud-who");
    c.setAttribute("role", "cell");
    c.setAttribute("data-l", "操作人");
    var name = e.name || e.login || "";
    if (!name) { c.textContent = "—"; return c; }
    var w = el("span", "who", name);
    // Same shape as C.who (§13.4: name first, 「登录名 · IP」 in the
    // tooltip), built as DOM so no field passes through innerHTML;
    // tabindex makes the tooltip keyboard-reachable (K5).
    var tip = [e.login, e.ip].filter(Boolean).join(" · ");
    if (tip) {
      w.setAttribute("data-tip", tip);
      w.setAttribute("data-tip-title", "操作人");
      w.setAttribute("tabindex", "0");
    }
    c.appendChild(w);
    return c;
  }
  function rowOf(e) {
    var r = el("div", "aud-row" + (e.legacy ? " is-legacy" : ""));
    r.setAttribute("role", "row");
    if (e.legacy) r.setAttribute("data-legacy", "1");
    r.appendChild(cell("aud-time num", C.fmtTime(e.time)));
    if (e.legacy) {
      var raw = el("span", "aud-c aud-raw");
      raw.setAttribute("role", "cell");
      var badge = el("span", "cap aud-old", "旧格式");
      badge.setAttribute("data-tone", "legacy");
      badge.setAttribute("tabindex", "0");
      badge.setAttribute("data-tip-title", "旧格式");
      badge.setAttribute("data-tip", "0.8.2 之前写下的文本行，字段没能解析出来，按原文显示");
      raw.appendChild(badge);
      raw.appendChild(el("span", "mono aud-raw-text", e.raw || ""));
      r.appendChild(raw);
      return r;
    }
    r.appendChild(whoCell(e));
    r.appendChild(cell("aud-ip mono", e.ip, "来源 IP"));
    r.appendChild(cell("aud-action", e.action, "动作"));
    r.appendChild(cell("aud-object mono", e.object, "对象"));
    r.appendChild(cell("aud-result", e.result, "结果"));
    return r;
  }
  // L-2（设计一致性批）：空状态带 72px 图标块（.empty .art，公共样式），
  // 错误态用 danger 色调卡 + 三角叹号。The glyph is parsed from
  // the shared icon set with DOMParser — this file never assigns
  // innerHTML (g1 static gate; log data must not become markup).
  function svgIcon(name) {
    var doc = new DOMParser().parseFromString(
      '<svg xmlns="http://www.w3.org/2000/svg" class="i" viewBox="0 0 24 24">' +
      (C.ICON_PATHS[name] || "") + "</svg>", "image/svg+xml");
    return document.importNode(doc.documentElement, true);
  }
  function emptyState(title, text, isError) {
    var box = el("div", "empty");
    var art = el("div", "art");
    art.setAttribute("data-tone", isError ? "danger" : "idle");
    art.appendChild(svgIcon(isError ? "alert-triangle" : "file"));
    box.appendChild(art);
    box.appendChild(el("h3", "", title));
    if (text) box.appendChild(el("p", "", text));
    return box;
  }
  function show(nodes) {
    rowsEl.textContent = "";
    nodes.forEach(function (n) { rowsEl.appendChild(n); });
  }
  function setPagerBtn(b, on) {
    if (on) b.removeAttribute("aria-disabled"); else b.setAttribute("aria-disabled", "true");
  }
  function renderResult(q, r) {
    var entries = r.entries || [];
    var total = Number(r.total) || 0;
    var size = Number(r.page_size) || 100;
    var page = Number(r.page) || 1;
    var pages = Math.max(1, Math.ceil(total / size));
    sumEl.textContent = "时间范围：" + rangeText(q) + " · " +
      (total ? "共 " + total + " 条 · 第 " + page + " / " + pages + " 页（每页 " + size + " 条）" : "没有匹配的记录");
    if (!entries.length) {
      show([emptyState(total ? "这一页没有记录" : "没有匹配的记录", total ? "回到第 1 页看看。" : "换个时间范围或关键词再查。")]);
    } else {
      show(entries.map(rowOf));
    }
    pageNow = page;
    pager.hidden = !(total > size || page > 1);
    pageEl.textContent = "第 " + page + " / " + pages + " 页";
    setPagerBtn(prevBtn, page > 1);
    setPagerBtn(nextBtn, !!r.truncated);
  }
  function renderError(e) {
    var code = C.code(e);
    var detail = e.body && e.body.detail ? "（" + e.body.detail + "）" : "";
    pager.hidden = true;
    if (e.status === 401 || code === "unauthorized") {
      C.say(msgEl, "登录已过期，请重新登录后再查看。", true);
      sumEl.textContent = "";
      show([emptyState("登录已过期", "重新登录后回到本页即可。", true)]);
      return;
    }
    if (e.status === 403 || code === "forbidden" || code === "admin_required") {
      // Role resolved per request (§0.7): the account may have lost
      // the sysadmin role since the shell rendered.
      C.say(msgEl, e.message, true);
      sumEl.textContent = "";
      show([emptyState("没有权限查看审计日志", "只有系统管理员可以查看。服务器的答复：" + e.message, true)]);
      Array.prototype.forEach.call(form.elements, function (x) { x.disabled = true; });
      return;
    }
    // audit_range_too_long / bad_request / illegal time …: the
    // server's own wording (with the span in `detail`), verbatim.
    C.say(msgEl, e.message + detail, true);
    sumEl.textContent = "";
    show([emptyState("没有查到记录", "按上面的提示调整查询条件后再查。", true)]);
  }

  // ---------- running a query ----------
  function run(q, page) {
    var mine = ++seq;
    var body = {};
    Object.keys(q).forEach(function (k) { body[k] = q[k]; });
    body.page = page;
    tableEl.setAttribute("aria-busy", "true");
    C.say(msgEl, "");
    var work = C.api("/api/admin/audit/list", body).then(function (r) {
      if (mine !== seq) return;
      applied = q;
      renderResult(q, r);
    }, function (e) {
      if (mine !== seq) return;
      renderError(e);
    }).then(function () {
      if (mine === seq) tableEl.removeAttribute("aria-busy");
    });
    return C.busy(goBtn, work, "查询中…");
  }
  form.addEventListener("submit", function (e) {
    e.preventDefault();
    var q = readQuery();
    if (q.bad) { C.say(msgEl, q.bad, true); return; }
    run(q, 1);
  });
  // Editing either time field switches to 「自定义」; picking a
  // quick range clears them (the summary line states the window).
  [fromIn, toIn].forEach(function (inp) {
    inp.addEventListener("input", function () { setQuick("custom"); });
  });
  form.querySelectorAll('input[name="aud-quick"]').forEach(function (r) {
    r.addEventListener("change", function () {
      if (r.value !== "custom") { fromIn.value = ""; toIn.value = ""; }
    });
  });
  document.getElementById("aud-reset").addEventListener("click", function () {
    [fromIn, toIn, userIn, actionIn, objectIn].forEach(function (x) { x.value = ""; });
    setQuick("7");
    run({}, 1);
  });
  prevBtn.addEventListener("click", function () {
    if (prevBtn.getAttribute("aria-disabled") === "true" || !applied) return;
    run(applied, pageNow - 1);
  });
  nextBtn.addEventListener("click", function () {
    if (nextBtn.getAttribute("aria-disabled") === "true" || !applied) return;
    run(applied, pageNow + 1);
  });

  run({}, 1);
})();
