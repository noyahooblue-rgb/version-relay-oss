// upload.js — browser side of the chunked upload protocol (§4)
// with the queue drawer (components.md 2.6 / motion.md), the
// 0.8.2 queue semantics (contract §2.2 Q1/Q2) and the
// unfinished-upload capsule (§0.6 + §2.4 Q3).
//
// Per added batch, targets are pre-checked as a group
// (/api/upload/precheck): same-named FILES join the R4 batch
// replace-confirmation — one checkbox for the
// whole batch, default NOT replaced; unconfirmed items end as
// 「已存在，未替换」. Folder collisions, file-vs-folder clashes
// and invalid names are 「已拦截」 and never upload. In-queue
// duplicates — the exact same target added again while the
// earlier item is still pending — are also 「已拦截」 (§9:
// same-name queue conflicts are refused, never merged); that
// verdict is decided locally in enqueueBatch because the server
// precheck only sees what is already on disk. Once the earlier
// item reaches a terminal state the target is released.
// The transfer itself is unchanged: local SHA256 → init
// (resume-aware) → missing chunks only → complete.
//
// Space reservations (§14.3): after the precheck, each batch's
// to-upload files open ONE server reservation
// (/api/space/reserve) with their declared sizes BEFORE anything
// starts; a refused reservation stops the whole batch and the
// drawer shows the server's numbers. Files confirmed in the R4
// replace step form a NEW batch with its own reservation. Every
// init carries its space_session; a failed, cancelled or removed
// item releases what it holds (upload session → abort; declared
// file only → reserve/drop).
//
// Q1 (contract §2.2): 取消 (hashing / uploading) aborts the
// upload session — or, before init, drops the file's declaration;
// 移出 (queued) drops the declaration; 重试 (failed) reserves
// again and re-inits the same target / size / sha256.
//
// #11 (0.8.3): the queue presents FOLDERS as
// items. Files added under a top folder render inside one group
// container (header = folder name / file count / total size /
// aggregate progress; cancel / remove / retry act on the whole
// group under the Q1 semantics). A folder whose name is already
// taken — by a folder on disk in the current directory, or by a
// non-terminal queue entry at or under the folder's target — is
// intercepted AS A WHOLE: one blocked pseudo-item, never merged,
// never mixed file-by-file into the existing folder. The
// transfer machinery below stays per-file and unchanged: code
// checks proved a same-name upload can never overwrite (in-queue
// duplicate interception + server precheck + complete-time 409),
// so this batch changes presentation and interception only.
// 0.8.3 第二批 F: the same-name check is CASE-INSENSITIVE (both
// sides lower-cased) — the Windows deployment's file system
// treats 「Docs」 and 「docs」 as one folder, so they must be
// intercepted as a whole with the 「不会合并」 notice instead of
// failing file by file at the server's case-collision check.
// Q2: when the whole queue has landed in an UNSEALED valid type
// layer, the drawer offers 「封版」 and, once sealed, 「上传到
// JFrog」 with the checkboxes preset from the full plan's precheck
// (empty / resume checked; consistent / blocked / undetermined /
// empty folders disabled with the reason; a passing 「重新检查」
// enables and checks the folder).
// Q3: the caller's unfinished sessions (/api/upload/unfinished)
// drive the bottom-right capsule 「有 N 个文件未传完」 and the
// drawer's resume / abandon list. Resuming needs the user to pick
// the file again; size and sha256 must both match the session
// record, otherwise the resume stops with a mismatch notice.
//
// Errors branch on the envelope `code` (contract §0.2) through
// VRC.code — never on the Chinese message text.
(function () {
  "use strict";
  var cfg = window.__VR__ || {};
  var C = window.VRC || (window.VRC = {});
  var csrf = cfg.csrf || "";
  var baseDir = cfg.dir || "";
  var HASH_SLICE = 4 * 1024 * 1024;
  var MAX_PARALLEL_FILES = 3;
  var LEAVE_MSG = "有文件正在上传，离开将中断上传";
  var UNF_POLL_MS = 60000;

  if (!csrf) return;

  function code(e) { return C.code(e); }
  function esc(s) { return C.esc(s); }
  function encPath(rel) { return C.encPath(rel); }

  // Icons come from the shared set (app.js VR.icon, 公共部分批).
  var ICON = {
    x: C.icon("x"),
    retry: C.icon("retry"),
    file: C.icon("file"),
    pause: C.icon("pause-circle"),
    alert: C.icon("alert-circle", "i-sm"),
    info: C.icon("info-circle", "i-sm"),
    check: C.icon("check-circle"),
    lock: C.icon("lockmark", "lockmark"),
    up: C.icon("cloud-up"),
    refresh: C.icon("refresh"),
    chev: C.icon("chev", "i-sm chev"),
    folder: C.icon("folder")
  };

  // ---------- drawer scaffolding ----------
  var drawer = document.createElement("section");
  drawer.className = "drawer glass glass-strong";
  drawer.id = "upload-drawer";
  drawer.setAttribute("aria-labelledby", "ud-title");
  drawer.hidden = true;
  drawer.innerHTML =
    '<div class="drawer-head"><div class="grow">' +
    '<h2 id="ud-title">上传队列 · 0 项</h2>' +
    '<div class="l2" id="ud-line2"></div>' +
    '<div class="l3" id="ud-line3"></div></div>' +
    '<button type="button" class="btn btn-ghost btn-sm btn-icon" id="ud-close" aria-label="收起上传队列（上传在后台继续）" data-tip="收起成小胶囊，上传在后台继续"><svg class="i" viewBox="0 0 24 24"><path d="M6 9.5l6 6 6-6"/></svg></button></div>' +
    '<div id="ud-alerts"></div>' +
    '<div class="drawer-body" id="ud-body" aria-live="polite">' +
    '<div id="ud-next" class="ud-next" hidden></div>' +
    '<div id="ud-unf" class="ud-unf" hidden></div></div>' +
    '<div class="drawer-foot"><span class="grow muted" id="ud-foot-note"></span>' +
    '<button type="button" class="btn btn-sm" id="ud-clear">清空已完成</button></div>';
  document.body.appendChild(drawer);
  var fab = document.createElement("button");
  fab.type = "button";
  fab.className = "fab-pill glass glass-strong";
  fab.id = "upload-fab";
  fab.setAttribute("aria-label", "展开上传队列");
  fab.hidden = true;
  fab.innerHTML = '<span class="ring" id="ud-ring"></span><span id="ud-fab-text">上传队列</span>';
  document.body.appendChild(fab);
  // Q3 capsule (§0.6): separate from the queue pill; stacks above
  // it when both are visible. ≤720px it is hidden with the drawer
  // (app.css hides .fab-pill there: phones only browse/download).
  var pill = document.createElement("button");
  pill.type = "button";
  pill.className = "fab-pill glass glass-strong unf-pill";
  pill.id = "unfinished-pill";
  pill.hidden = true;
  pill.innerHTML = '<span class="unf-ico" aria-hidden="true">' + ICON.pause + '</span><span id="unf-pill-text"></span>';
  document.body.appendChild(pill);
  var bodyEl = drawer.querySelector("#ud-body");
  var nextEl = drawer.querySelector("#ud-next");
  var unfEl = drawer.querySelector("#ud-unf");

  var R4_ID = "ud-r4";
  var items = [];
  var nextId = 1;
  var running = 0;
  var drawerOpen = false;

  var reducedMotion = !!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
  // The page keeps room at the bottom for the drawer / pill so
  // the last list rows are never hidden behind them.
  function reserveSpace() {
    var h = drawerOpen ? drawer.getBoundingClientRect().height + 24 : (!fab.hidden || !pill.hidden ? 72 : 0);
    document.documentElement.style.setProperty("--drawer-space", Math.round(h) + "px");
  }
  if (window.ResizeObserver) new ResizeObserver(reserveSpace).observe(drawer);
  function openDrawer() {
    var wasOpen = drawerOpen;
    drawerOpen = true;
    drawer.hidden = false;
    fab.hidden = true;
    renderPill();
    if (!wasOpen) {
      drawer.animate(
        reducedMotion
          ? [{ opacity: 0 }, { opacity: 1 }]
          : [{ opacity: 0, transform: "translateY(12px) scale(.98)" }, { opacity: 1, transform: "none" }],
        { duration: 280, easing: "cubic-bezier(.2,.9,.25,1.15)" }
      );
      var closeBtn = drawer.querySelector("#ud-close");
      if (closeBtn) closeBtn.focus();
    }
    reserveSpace();
  }
  function closeDrawer() {
    // Items still waiting for the replace confirmation default to
    // NOT replaced.
    items.forEach(function (it) {
      if (it.state === "waiting-confirm") {
        it.state = "skipped";
        setCap(it, "idle", "已存在，未替换");
        setStage(it, "未确认替换，已跳过（文件未动）");
        releaseUpload(it);
      }
    });
    var r4 = document.getElementById(R4_ID);
    if (r4) r4.remove();
    drawerOpen = false;
    drawer.hidden = true;
    if (items.length) fab.hidden = false;
    renderHead();
    renderPill();
    reserveSpace();
    if (items.length) fab.focus();
    else if (!pill.hidden) pill.focus();
    applyReload();
  }
  fab.addEventListener("click", openDrawer);
  drawer.querySelector("#ud-close").addEventListener("click", closeDrawer);
  drawer.querySelector("#ud-clear").addEventListener("click", function () {
    items = items.filter(function (it) {
      var fin = isTerminal(it.state);
      if (fin && it.row) it.row.remove();
      return !fin;
    });
    if (!items.length && !unf.length && (!q2.state || q2.state === "dismissed")) { drawerOpen = false; drawer.hidden = true; fab.hidden = true; }
    renderHead();
    renderPill();
    reserveSpace();
  });

  // ---------- item rows ----------
  // Queue-item capsules keep their own icon set (danger = ×,
  // idle = ticked circle), which differs from the shared default
  // VR.CAP_ICONS — kept as-is (no visual change in the 公共部分批;
  // unifying the two sets is a design decision, see REPORT).
  var CAP_ICONS = {
    progress: '<span class="spin-dot"></span>',
    uploaded: C.icon("check"),
    danger: C.icon("x"),
    pending: C.icon("alert-circle"),
    idle: C.icon("check-circle-2")
  };
  function capHTML(tone, text) { return C.cap(tone, text, { icons: CAP_ICONS }); }
  var TERMINAL = { done: 1, failed: 1, skipped: 1, blocked: 1, cancelled: 1 };
  function isTerminal(state) { return !!TERMINAL[state]; }
  function addRow(it) {
    var el = document.createElement("div");
    el.className = "qitem";
    el.setAttribute("data-qid", String(it.id));
    el.innerHTML =
      '<span class="tile tile-sm" data-ft="other">' + ICON.file + "</span>" +
      '<span class="nm"><span class="ellipsis">' + esc(it.relPath) + '</span><span class="cap-slot"></span></span>' +
      '<span class="acts"></span>' +
      '<span class="ds">' + esc(it.target) + " · " + C.fmtSize(it.file.size) + "</span>" +
      '<span class="bars"><span class="prog" data-tone="progress"><i></i></span>' +
      '<span class="stage"><span class="k stg">排队中</span><span class="pct"></span></span></span>';
    // #11: folder members render inside their group container;
    // loose files keep the flat list exactly as before.
    if (it.group) ensureGroupEl(it.group).querySelector(".qgroup-items").appendChild(el);
    else bodyEl.appendChild(el);
    it.row = el;
    it.capSlot = el.querySelector(".cap-slot");
    it.prog = el.querySelector(".prog > i");
    it.stageEl = el.querySelector(".stg");
    it.pctEl = el.querySelector(".pct");
    it.actsEl = el.querySelector(".acts");
    setCap(it, "idle", "排队中");
  }
  function setCap(it, tone, text) {
    if (it.capSlot) it.capSlot.innerHTML = capHTML(tone, text);
    it.capText = text;
  }
  function setStage(it, text) { if (it.stageEl) it.stageEl.textContent = text; }
  // rc6 B1: one progress number per file. Hashing owns the
  // first HASH_WEIGHT, the transfer the rest (xferFrac). Within
  // one attempt the number only grows; a retry starts over with
  // `reset`. Every change schedules a head repaint (<= 4/s), so
  // the queue's total — sum(size x frac) / sum(size) — moves
  // with the rows instead of waiting for a state change or the
  // 60 s poll.
  var HASH_WEIGHT = 0.2;
  // The last chunk stops at 99%: 100% means the server has checked and
  // placed the file (complete() succeeded), not "all bytes sent".
  var XFER_CAP = 0.99;
  function xferFrac(done, total) {
    return Math.min(XFER_CAP, HASH_WEIGHT + (1 - HASH_WEIGHT) * (total ? done / total : 1));
  }
  // One rounding rule for rows, groups and the total.
  function pctOf(frac) { return Math.floor(frac * 100 + 1e-9); }
  function setProgress(it, frac, reset) {
    if (!(frac >= 0)) frac = 0;
    if (frac > 1) frac = 1;
    if (!reset && it.frac && frac < it.frac) frac = it.frac;
    if (it.prog) it.prog.style.setProperty("--v", String(frac));
    if (it.pctEl) it.pctEl.textContent = pctOf(frac) + "%";
    it.frac = frac;
    scheduleHead();
  }
  var HEAD_MIN_MS = 250;
  var headTimer = null, headLast = 0;
  function scheduleHead() {
    if (headTimer) return;
    var wait = Math.max(0, HEAD_MIN_MS - (Date.now() - headLast));
    headTimer = setTimeout(function () {
      headTimer = null;
      headLast = Date.now();
      renderHead();
    }, wait);
  }
  // Q1 row actions, one set per state; rebuilt only when the
  // state changes so keyboard focus is not thrown away.
  function actsFor(it) {
    switch (it.state) {
      case "hashing":
      case "uploading":
        return '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-q-act="cancel" aria-label="取消 ' + esc(it.relPath) + '" data-tip="取消这一项：中止上传，已传的部分丢弃，预留的空间释放">' + ICON.x + "</button>";
      case "queued":
        return '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-q-act="remove" aria-label="移出队列 ' + esc(it.relPath) + '" data-tip="移出队列：不上传，释放为它预留的空间">' + ICON.x + "</button>";
      case "failed":
        return '<button type="button" class="btn btn-sm" data-q-act="retry">' + ICON.retry + "重试</button>" +
          '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-q-act="remove" aria-label="移出队列 ' + esc(it.relPath) + '" data-tip="移出队列">' + ICON.x + "</button>";
      case "blocked":
        return '<button type="button" class="btn btn-sm" data-q-act="remove">移出队列</button>';
      default:
        return "";
    }
  }
  function renderActs(it) {
    if (!it.actsEl) return;
    var sig = it.state + (it.cancelled ? ":c" : "");
    if (it.actsSig === sig) return;
    it.actsSig = sig;
    it.actsEl.innerHTML = it.cancelled ? "" : actsFor(it);
  }
  bodyEl.addEventListener("click", function (e) {
    var gb = e.target.closest && e.target.closest("[data-qg-act]");
    if (gb) {
      var gel = gb.closest("[data-qgroup]");
      if (gel) groupAct(gel.getAttribute("data-qgroup"), gb.getAttribute("data-qg-act"));
      return;
    }
    var b = e.target.closest && e.target.closest("[data-q-act]");
    if (!b) return;
    var row = b.closest(".qitem[data-qid]");
    var it = row && itemById(Number(row.getAttribute("data-qid")));
    if (!it) {
      // #11: a whole-folder block pseudo-item's button lives in
      // its group header, not in a .qitem row.
      var ghead = b.closest("[data-qgroup]");
      if (ghead) it = folderBlockOf(ghead.getAttribute("data-qgroup"));
    }
    if (!it) return;
    var act = b.getAttribute("data-q-act");
    if (act === "cancel") cancelItem(it);
    else if (act === "remove") removeItem(it);
    else if (act === "retry") retryItem(it);
  });
  function itemById(id) {
    for (var i = 0; i < items.length; i++) if (items[i].id === id) return items[i];
    return null;
  }

  // ---------- #11: folder groups ----------
  var groupEls = {};
  function folderBlockOf(name) {
    for (var i = 0; i < items.length; i++) {
      if (items[i].folderBlock && items[i].group === name) return items[i];
    }
    return null;
  }
  function groupMembers(name) {
    return items.filter(function (it) { return it.group === name && !it.folderBlock; });
  }
  function ensureGroupEl(name) {
    if (groupEls[name]) return groupEls[name];
    var gel = document.createElement("div");
    gel.className = "qgroup";
    gel.setAttribute("data-qgroup", name);
    gel.innerHTML =
      '<div class="qgroup-head">' +
      '<span class="tile tile-sm" data-ft="folder">' + ICON.folder + "</span>" +
      '<span class="nm"><span class="ellipsis">' + esc(name) + '</span><span class="cap-slot"></span></span>' +
      '<span class="acts"></span>' +
      '<span class="ds"></span>' +
      '<span class="bars"><span class="prog" data-tone="progress"><i></i></span>' +
      '<span class="stage"><span class="stg"></span><span class="pct"></span></span></span></div>' +
      '<div class="qgroup-items"></div>';
    bodyEl.appendChild(gel);
    groupEls[name] = gel;
    return gel;
  }
  // Group-level actions reuse the per-item Q1 operations on every
  // member they apply to (cancel only touches hashing/uploading
  // members, remove only non-active ones, retry only failed ones —
  // cancelItem / removeItem / retryItem each guard their states).
  function groupAct(name, act) {
    var members = groupMembers(name).slice();
    if (act === "cancel") members.forEach(cancelItem);
    else if (act === "remove") members.forEach(removeItem);
    else if (act === "retry") members.forEach(retryItem);
  }
  function groupActsHTML(state, anyFailed) {
    if (state === "active") {
      return '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-qg-act="cancel" aria-label="取消整个文件夹" data-tip="取消整个文件夹：中止正在传的文件，已传的部分丢弃，预留的空间释放">' + ICON.x + "</button>";
    }
    if (state === "queued") {
      return '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-qg-act="remove" aria-label="移出整个文件夹" data-tip="移出整个文件夹：不上传，释放为它预留的空间">' + ICON.x + "</button>";
    }
    if (state === "failed") {
      return '<button type="button" class="btn btn-sm" data-qg-act="retry">' + ICON.retry + "重试失败项</button>" +
        '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-qg-act="remove" aria-label="移出整个文件夹" data-tip="移出整个文件夹">' + ICON.x + "</button>";
    }
    return "";
  }
  // refreshGroup re-renders one group header from its members:
  // aggregate state, byte-weighted progress and counts. A
  // whole-folder block keeps the header it was created with
  // (only its facts line is refreshed). An emptied group is
  // removed from the drawer.
  function refreshGroup(name) {
    var gel = groupEls[name];
    if (!gel) return;
    var members = groupMembers(name);
    var block = folderBlockOf(name);
    if (!members.length && !block) {
      gel.remove();
      delete groupEls[name];
      return;
    }
    var dirTarget = (baseDir ? baseDir + "/" : "") + name;
    var dsEl = gel.querySelector(".qgroup-head .ds");
    if (block) {
      dsEl.textContent = dirTarget + " · " + (block.memberCount || 0) + " 个文件 · " + C.fmtSize(block.file.size);
      return;
    }
    var total = 0, doneB = 0, byState = {};
    members.forEach(function (m) {
      total += m.file.size;
      doneB += m.file.size * (m.frac || 0);
      byState[m.state] = (byState[m.state] || 0) + 1;
    });
    dsEl.textContent = dirTarget + " · " + members.length + " 个文件 · " + C.fmtSize(total);
    var state = "done";
    if (members.some(function (m) { return m.state === "hashing" || m.state === "uploading" || m.state === "prechecking"; })) state = "active";
    else if (members.some(function (m) { return m.state === "queued" || m.state === "waiting-confirm"; })) state = "queued";
    else if (byState.failed) state = "failed";
    var capSlot = gel.querySelector(".qgroup-head .cap-slot");
    var stgEl = gel.querySelector(".qgroup-head .stg");
    var pctEl = gel.querySelector(".qgroup-head .pct");
    var barEl = gel.querySelector(".qgroup-head .prog > i");
    var frac = total ? doneB / total : (state === "done" ? 1 : 0);
    if (barEl) barEl.style.setProperty("--v", String(frac));
    if (pctEl) pctEl.textContent = pctOf(frac) + "%";
    var bits = [];
    if (byState.done) bits.push("已完成 " + byState.done);
    if (byState.blocked) bits.push("已拦截 " + byState.blocked);
    if (byState.skipped) bits.push("已跳过 " + byState.skipped);
    if (byState.cancelled) bits.push("已取消 " + byState.cancelled);
    if (state === "active") { capSlot.innerHTML = capHTML("progress", "上传中"); stgEl.textContent = "上传中" + (bits.length ? " · " + bits.join(" · ") : ""); }
    else if (state === "queued") { capSlot.innerHTML = capHTML("idle", "排队中"); stgEl.textContent = "排队中" + (bits.length ? " · " + bits.join(" · ") : ""); }
    else if (state === "failed") { capSlot.innerHTML = capHTML("danger", "有失败"); stgEl.textContent = "失败 " + byState.failed + (bits.length ? " · " + bits.join(" · ") : ""); }
    else { capSlot.innerHTML = capHTML("uploaded", "已处理"); stgEl.textContent = bits.join(" · ") || "已处理"; }
    var actsEl = gel.querySelector(".qgroup-head .acts");
    var acts = groupActsHTML(state, !!byState.failed);
    if (actsEl && actsEl.innerHTML !== acts) actsEl.innerHTML = acts;
    gel.classList.toggle("is-failed", state === "failed");
  }
  function refreshGroups() {
    Object.keys(groupEls).forEach(refreshGroup);
  }

  function counts() {
    var c = { total: items.length, active: 0, queued: 0, blocked: 0, done: 0, failed: 0, skipped: 0, waiting: 0, cancelled: 0 };
    items.forEach(function (it) {
      if (it.state === "hashing" || it.state === "uploading") c.active++;
      else if (it.state === "queued" || it.state === "prechecking") c.queued++;
      else if (it.state === "blocked") c.blocked++;
      else if (it.state === "done") c.done++;
      else if (it.state === "failed") c.failed++;
      else if (it.state === "skipped") c.skipped++;
      else if (it.state === "waiting-confirm") c.waiting++;
      else if (it.state === "cancelled") c.cancelled++;
    });
    return c;
  }
  function renderHead() {
    var c = counts();
    items.forEach(renderActs);
    refreshGroups();
    drawer.querySelector("#ud-title").textContent = "上传队列 · " + c.total + " 项";
    var l2 = [];
    if (c.active) l2.push("正在上传 " + c.active);
    if (c.queued) l2.push("等待 " + c.queued);
    if (c.waiting) l2.push("待确认替换 " + c.waiting);
    if (c.blocked) l2.push('<span class="bad">已拦截 ' + c.blocked + "</span>");
    if (c.failed) l2.push('<span class="bad">失败 ' + c.failed + "</span>");
    if (c.cancelled) l2.push("已取消 " + c.cancelled);
    var empty = !items.length && unf.length ? "有 " + unf.length + " 个文件未传完，可以续传或放弃" : "队列已清空";
    drawer.querySelector("#ud-line2").innerHTML = l2.join(" · ") || esc(empty);
    var totalBytes = items.reduce(function (a, it) { return a + it.file.size; }, 0);
    var doneBytes = items.reduce(function (a, it) { return a + it.file.size * (it.frac || 0); }, 0);
    var allDone = items.length && items.every(function (it) { return it.state === "done"; });
    var pct = totalBytes ? pctOf(doneBytes / totalBytes) : (allDone ? 100 : 0);
    drawer.querySelector("#ud-line3").textContent =
      items.length ? "总进度 " + pct + "% · 已完成 " + c.done + "/" + c.total : "";
    var ring = document.getElementById("ud-ring");
    if (ring) ring.style.setProperty("--ring", String(pct));
    var ft = document.getElementById("ud-fab-text");
    if (ft) ft.textContent = "上传队列 · " + c.total + " 项（" + pct + "%）";
    drawer.querySelector("#ud-foot-note").textContent =
      c.waiting ? "有文件在等你确认是否替换（默认不替换）" : (c.blocked || c.failed ? "需要处理的写在每一项下面；被拦截的不会上传，其余照常进行。" : "");
    checkQ2();
    renderPill();
  }

  // ---------- Q1: cancel / remove / retry ----------
  function cancelledErr() { var e = new Error("已取消"); e.cancelled = true; return e; }
  function cancelItem(it) {
    if (it.state !== "hashing" && it.state !== "uploading") return;
    it.cancelled = true;
    setStage(it, "正在取消…");
    renderActs(it);
  }
  function removeItem(it) {
    if (it.state === "hashing" || it.state === "uploading") { cancelItem(it); return; }
    if (it.state === "queued") {
      // A queued item holds at most a declared file in its batch
      // reservation (no upload session yet): drop just that file.
      // Still waiting for the reservation answer: reserveFor drops
      // it as soon as the session id arrives.
      it.removed = true;
      releaseUpload(it);
    }
    items = items.filter(function (x) { return x !== it; });
    if (it.row) it.row.remove();
    renderHead();
    pump();
  }
  function retryItem(it) {
    if (it.state !== "failed") return;
    it.row.classList.remove("is-failed", "is-blocked");
    it.state = "queued";
    it.holdStart = true;
    it.cancelled = false;
    it.reReserveTried = false;
    it.resumeId = ""; // the failed attempt's session was aborted
    setProgress(it, 0, true);
    setCap(it, "idle", "排队中");
    setStage(it, "重试：重新预留空间…");
    renderHead();
    reserveFor([it]).then(function () {
      if (it.state === "queued") setStage(it, "重试：排队中");
      pump();
      renderHead();
    });
  }

  // ---------- R4 batch replace confirmation ----------
  function renderR4() {
    var old = document.getElementById(R4_ID);
    if (old) old.remove();
    var waiting = items.filter(function (it) { return it.state === "waiting-confirm"; });
    if (!waiting.length) { renderHead(); return; }
    var box = document.createElement("div");
    box.className = "jrow is-blocked";
    box.id = R4_ID;
    var names = waiting.map(function (it) { return "<li>" + esc(it.relPath) + "</li>"; }).join("");
    box.innerHTML =
      "<header><h3>" + waiting.length + " 个文件已存在，将被替换</h3></header>" +
      '<ul class="t13" style="margin:0;padding-left:18px;max-height:120px;overflow:auto">' + names + "</ul>" +
      '<label class="check-label"><span class="check"><input type="checkbox" id="ud-r4-check">' +
      '<svg class="ck" viewBox="0 0 22 22"><rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6"/><path class="ck-mark" d="M6 11.5l3.5 3.5L16 8"/></svg></span>' +
      "替换这些文件（旧文件移入回收区，可恢复）</label>" +
      '<div class="row"><button type="button" class="btn btn-primary btn-sm" id="ud-r4-go" disabled>开始替换上传</button>' +
      '<button type="button" class="btn btn-ghost btn-sm" id="ud-r4-skip">不替换，跳过这些</button></div>' +
      '<p class="t12 muted">不确认的会标「已存在，未替换」跳过，其余文件照常上传。</p>';
    bodyEl.insertBefore(box, unfEl.nextSibling);
    var check = box.querySelector("#ud-r4-check");
    var go = box.querySelector("#ud-r4-go");
    check.addEventListener("change", function () { go.disabled = !check.checked; });
    go.addEventListener("click", function () {
      if (!check.checked) return;
      // Confirmed replacements form a NEW batch (§14.3); items
      // that arrived via the complete-time fallback already hold
      // a declared entry and keep it.
      var fresh = waiting.filter(function (it) { return !it.spaceSession; });
      waiting.forEach(function (it) {
        it.overwrite = true;
        it.state = "queued";
        it.holdStart = !!fresh.length && !it.spaceSession;
        setCap(it, "idle", "排队中");
        setStage(it, "已确认替换，排队中");
      });
      box.remove();
      renderHead();
      if (fresh.length) {
        reserveFor(fresh).then(function () { pump(); renderHead(); });
      } else {
        pump();
      }
    });
    box.querySelector("#ud-r4-skip").addEventListener("click", function () {
      waiting.forEach(function (it) {
        it.state = "skipped";
        setCap(it, "idle", "已存在，未替换");
        setStage(it, "未确认替换，已跳过（文件未动）");
        releaseUpload(it);
      });
      box.remove();
      renderHead();
    });
    renderHead();
  }

  // ---------- §14.3 space reservation ----------
  function showSpaceAlert(title, text, withCleanBtn) {
    var area = document.getElementById("ud-alerts");
    if (!area) return;
    area.innerHTML =
      '<div class="jrow is-blocked" style="margin:12px 16px 0">' +
      "<header><h3>" + esc(title) + "</h3></header>" +
      '<p class="t13">' + esc(text) + "</p>" +
      (withCleanBtn
        ? '<div class="row"><a class="btn btn-primary btn-sm" href="/settings/space">去清理空间</a></div>'
        : "") +
      "</div>";
  }
  function clearSpaceAlert() {
    var area = document.getElementById("ud-alerts");
    if (area) area.innerHTML = "";
  }
  // Renders a §14.3 refusal by its `code` (contract §0.2). Every
  // number comes from the server's `numbers` snapshot — the
  // frontend formats, it never invents figures. Quota and disk
  // read differently (§14.4 C6): the disk text points at the
  // trash, because deleting alone does not free disk until the
  // trash is emptied. `disk_unknown` (the disk probe failed) gets
  // 「请稍后重试」 — no cleanup guidance; the backend is adding
  // that dedicated code (until it lands, the probe failure still
  // arrives as disk_insufficient and reads as the disk case).
  function showSpaceRefusal(nums, refusalCode, errText) {
    var thisTotal = nums.this_total || 0;
    switch (refusalCode) {
      case "disk_unknown":
        showSpaceAlert("无法确认磁盘空间",
          "暂时无法确认磁盘空间，本次上传未开始。请稍后重试。", false);
        return;
      case "batch_deleting":
        showSpaceAlert("暂时无法开始", (errText || "目标批次正在删除") + "，本次上传未开始。", false);
        return;
      case "disk_insufficient":
        var avail = (nums.free || 0) - (nums.reserved || 0);
        if (avail < 0) avail = 0;
        showSpaceAlert("磁盘空间不足",
          "本次 " + C.fmtSize(thisTotal) + "，磁盘可用约 " + C.fmtSize(avail) +
          "（含安全余量）。请先清理旧批次；删除后还需清空回收区，磁盘空间才会真正释放。",
          true);
        return;
      default: // quota_exceeded (and any refusal that carries numbers)
        var remaining = (nums.limit || 0) - (nums.used || 0) - (nums.reserved || 0);
        if (remaining < 0) remaining = 0;
        var short = thisTotal - remaining;
        if (short < 0) short = 0;
        showSpaceAlert("存储空间不足",
          "本次 " + C.fmtSize(thisTotal) + "，剩余空间 " + C.fmtSize(remaining) +
          "，还差 " + C.fmtSize(short) + "。请先清理旧批次。",
          true);
    }
  }
  // reserveFor opens ONE §14.3 reservation for a batch's to-upload
  // items and only then lets them start. A refusal with numbers
  // stops the whole batch (items failed, alert on top). Any other
  // coded 4xx refusal (frozen layer `sealed`, bad target, …)
  // marks the items blocked with the server's text. Uncoded /
  // network / 5xx failures fall back to ad-hoc queueing: since
  // rc3 the server opens an implicit single-file reservation for
  // a session-less init, so the bytes are held either way.
  function reserveFor(list) {
    if (!list.length) return Promise.resolve(true);
    var files = list.map(function (it) {
      return { target: it.target, size: it.file.size };
    });
    return postJSON("/api/space/reserve", { files: files }).then(function (resp) {
      list.forEach(function (it) {
        it.spaceSession = resp.session_id;
        it.holdStart = false;
        if (it.removed) releaseUpload(it); // removed while the answer was on its way
      });
      clearSpaceAlert();
      return true;
    }, function (err) {
      var c = code(err);
      var live = list.filter(function (it) { return !it.removed; });
      if (err.body && err.body.numbers) {
        showSpaceRefusal(err.body.numbers, c, err.message);
        live.forEach(function (it) {
          it.holdStart = false;
          it.state = "failed";
          it.row.classList.add("is-failed");
          setCap(it, "danger", "空间不足");
          setStage(it, "空间不足，未开始上传（见队列顶部提示）");
        });
        renderHead();
        return false;
      }
      if (c && err.status >= 400 && err.status < 500) {
        showSpaceAlert("暂时无法开始", err.message, false);
        live.forEach(function (it) {
          it.holdStart = false;
          it.state = "blocked";
          it.row.classList.add("is-blocked");
          setCap(it, "danger", "已拦截");
          setStage(it, err.message);
        });
        renderHead();
        return false;
      }
      // Network-class failure: fall back to ad-hoc queueing; any
      // session id the items carried is stale by definition here.
      list.forEach(function (it) { it.holdStart = false; it.spaceSession = ""; });
      return true;
    });
  }
  // releaseUpload releases whatever the item holds server-side:
  // an upload session is aborted (which also releases the file's
  // declared bytes); a declared file without a session is dropped
  // from its reservation (rc3, rc2 incremental item 2).
  function releaseUpload(it) {
    if (it.uploadId) {
      var uid = it.uploadId;
      it.uploadId = "";
      try { localStorage.removeItem(lsKey(it.target, it.file.size)); } catch (e) {}
      postJSON("/api/upload/abort", { upload_id: uid }).catch(function () {});
      return;
    }
    if (it.spaceSession) {
      var sid = it.spaceSession;
      it.spaceSession = "";
      postJSON("/api/space/reserve/drop", { session_id: sid, target: it.target }).catch(function () {});
    }
  }

  // ---------- transfer (protocol unchanged) ----------
  function api(path, options) {
    options = options || {};
    options.headers = options.headers || {};
    options.headers["X-CSRF-Token"] = C.csrf || csrf;
    // Envelope handling (status / body / code) is the shared
    // VR.request (app.js), the same one VR.api uses.
    return C.request(path, options);
  }
  function postJSON(path, obj) {
    return api(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(obj)
    });
  }
  // hashFile hashes in 4 MiB slices; `owner` (a queue item) may
  // be cancelled between slices.
  function hashFile(file, onProgress, owner) {
    var hasher = new window.Sha256();
    var offset = 0;
    function step() {
      if (owner && owner.cancelled) return Promise.reject(cancelledErr());
      if (offset >= file.size) return Promise.resolve(hasher.hex());
      var slice = file.slice(offset, offset + HASH_SLICE);
      return slice.arrayBuffer().then(function (buf) {
        hasher.update(new Uint8Array(buf));
        offset += buf.byteLength;
        if (onProgress) onProgress(offset / file.size);
        return step();
      });
    }
    if (file.size === 0) return Promise.resolve(hasher.hex());
    return step();
  }
  function lsKey(target, size) { return "vr-upload:" + target + ":" + size; }

  function uploadOne(it) {
    var file = it.file;
    var target = it.target;
    var session = null;
    function guard(v) { if (it.cancelled) throw cancelledErr(); return v; }
    function sendChunks(meta) {
      session = meta;
      var chunkSize = meta.chunk_size;
      var missing = [];
      for (var i = 0; i < meta.total_chunks; i++) {
        if (meta.bitmap.charAt(i) !== "1") missing.push(i);
      }
      var done = meta.received;
      setProgress(it, xferFrac(done, meta.total_chunks));
      setStage(it, "上传中 " + done + "/" + meta.total_chunks + " 块");
      var chain = Promise.resolve();
      missing.forEach(function (index) {
        chain = chain.then(function () {
          guard();
          var start = index * chunkSize;
          var blob = file.slice(start, Math.min(start + chunkSize, file.size));
          return api("/api/upload/chunk?id=" + encodeURIComponent(meta.upload_id) + "&index=" + index, {
            method: "POST",
            headers: { "Content-Type": "application/octet-stream" },
            body: blob
          }).then(function (m) {
            done = m.received;
            setProgress(it, xferFrac(done, m.total_chunks));
            if (!it.cancelled) setStage(it, "上传中 " + done + "/" + m.total_chunks + " 块");
          });
        });
      });
      return chain.then(function () { return meta; });
    }
    function markBlocked(text) {
      it.state = "blocked";
      it.row.classList.add("is-blocked");
      setCap(it, "danger", "已拦截");
      setStage(it, text);
    }
    function complete(overwrite) {
      return postJSON("/api/upload/complete", { upload_id: session.upload_id, overwrite: !!overwrite })
        .then(function (resp) {
          try { localStorage.removeItem(lsKey(target, file.size)); } catch (e) {}
          it.uploadId = "";
          setProgress(it, 1);
          it.state = "done";
          listingDirty = true; // 0.8.6 B5: the page behind the drawer has to catch up
          setCap(it, "uploaded", resp.replaced ? "已替换" : "已完成");
          setStage(it, resp.replaced ? "已替换（旧文件进回收区）" : "上传完成");
        })
        .catch(function (err) {
          var c = code(err);
          if (c === "target_exists" && !overwrite) {
            // Two cases share target_exists: the target appeared
            // AFTER init (someone else landed it — the server
            // aborted this session, R4 loser) or it already
            // existed at init (precheck raced — the session is
            // kept and an overwrite confirmation may follow). The
            // session's own status tells them apart.
            return postJSON("/api/upload/status", { upload_id: session.upload_id }).then(function () {
              it.state = "waiting-confirm";
              setCap(it, "pending", "待确认替换");
              setStage(it, "目标已存在，等你确认是否替换");
              renderR4();
            }, function (e2) {
              if (code(e2) === "session_not_found") {
                it.uploadId = "";
                try { localStorage.removeItem(lsKey(target, file.size)); } catch (e) {}
                markBlocked("同名文件刚刚被别人先传了上来，本次未覆盖");
                return;
              }
              it.state = "waiting-confirm";
              setCap(it, "pending", "待确认替换");
              setStage(it, "目标已存在，等你确认是否替换");
              renderR4();
            });
          }
          if (c === "sealed") {
            // A seal won the race: the server dropped the
            // reservation entry and the temp file (R1).
            it.uploadId = "";
            try { localStorage.removeItem(lsKey(target, file.size)); } catch (e) {}
            markBlocked(err.message);
            return;
          }
          throw err;
        });
    }
    // §14.3 renewal-by-any-progress (rc3): hashing produces no
    // server traffic, so ping the reservation every 20s meanwhile.
    var keepAlive = null;
    function stopKeepAlive() {
      if (keepAlive) { clearInterval(keepAlive); keepAlive = null; }
    }
    var shaP;
    if (it.sha) {
      // Retry / resume with the hash already known: leave
      // 「queued」 synchronously, or pump() would start it again.
      it.state = "uploading";
      setCap(it, "progress", "上传中");
      renderHead();
      shaP = Promise.resolve(it.sha);
    } else {
      it.state = "hashing";
      setCap(it, "progress", "处理中");
      setStage(it, "计算 SHA256…");
      renderHead();
      if (it.spaceSession) {
        keepAlive = setInterval(function () {
          if (it.spaceSession) {
            postJSON("/api/space/reserve/touch", { session_id: it.spaceSession }).catch(function () {});
          }
        }, 20000);
      }
      shaP = hashFile(file, function (frac) {
        setProgress(it, frac * HASH_WEIGHT);
        if (!it.cancelled) setStage(it, "算摘要 " + pctOf(frac) + "%");
      }, it);
    }
    return shaP
      .then(function (sha) {
        stopKeepAlive();
        it.sha = sha;
        guard();
        setStage(it, it.resumeId ? "核对断点…" : "初始化上传…");
        if (it.resumeId) {
          // Q3 resume: the session is known; its bitmap says which
          // chunks are still missing.
          return postJSON("/api/upload/status", { upload_id: it.resumeId }).catch(function (err) {
            if (code(err) === "session_not_found") {
              var e = new Error("未完成记录已失效（会话已过期或已放弃），请重新上传这个文件");
              e.code = "session_not_found";
              throw e;
            }
            throw err;
          });
        }
        var stored = null;
        try { stored = localStorage.getItem(lsKey(target, file.size)); } catch (e) {}
        var initBody = {
          target: target, size: file.size, sha256: sha,
          space_session: it.spaceSession || ""
        };
        function doInit() { return postJSON("/api/upload/init", initBody); }
        // A reservation that idled out (keep-alive never got
        // through, the tab slept, …) is refused at init with
        // `session_not_found`: re-reserve ONCE for just this file
        // and retry init under the new session. A refused
        // re-reserve has already rendered the over-limit
        // treatment — surface it as handled (rc3, rc2 item 1).
        function initWithRetry() {
          return doInit().catch(function (err) {
            var expired = code(err) === "session_not_found" && it.spaceSession;
            if (!expired || it.reReserveTried) throw err;
            it.reReserveTried = true;
            setStage(it, "预留已过期，重新预留…");
            return reserveFor([it]).then(function (ok) {
              if (!ok) {
                var handled = new Error("重新预留未成功");
                handled.handled = true;
                throw handled;
              }
              initBody.space_session = it.spaceSession || "";
              return doInit();
            });
          });
        }
        if (stored) {
          return postJSON("/api/upload/status", { upload_id: stored }).catch(function () {
            return initWithRetry();
          });
        }
        return initWithRetry();
      })
      .then(function (meta) {
        it.uploadId = meta.upload_id;
        try { localStorage.setItem(lsKey(target, file.size), meta.upload_id); } catch (e) {}
        guard();
        it.state = "uploading";
        setCap(it, "progress", "上传中");
        renderHead();
        return sendChunks(meta);
      })
      .then(function () {
        guard();
        setStage(it, "服务器校验中…");
        return complete(!!it.overwrite);
      })
      .catch(function (err) {
        stopKeepAlive();
        if (err.cancelled) {
          var hadSession = !!it.uploadId;
          releaseUpload(it);
          it.state = "cancelled";
          it.cancelled = false;
          setCap(it, "idle", "已取消");
          setStage(it, hadSession ? "已取消：上传已中止，已传的部分已丢弃" : "已取消：没有上传任何内容");
          return;
        }
        // Already rendered by the space-refusal path.
        if (err.handled) return;
        it.state = "failed";
        it.row.classList.add("is-failed");
        setCap(it, "danger", "失败");
        setStage(it, "失败：" + err.message);
        // §14.3: aborting the session releases this file's
        // declared reservation bytes right away.
        releaseUpload(it);
      })
      .then(function () { renderHead(); refreshUnfinishedSoon(); });
  }

  function pump() {
    while (running < MAX_PARALLEL_FILES) {
      var next = null;
      for (var i = 0; i < items.length; i++) {
        // holdStart: queued but its batch reservation has not
        // resolved yet (§14.3) — pump must not start it early.
        if (items[i].state === "queued" && !items[i].holdStart) { next = items[i]; break; }
      }
      if (!next) break;
      running++;
      uploadOne(next).then(function () {
        running--;
        pump();
        renderHead();
        settleCheck();
      });
    }
  }

  // ---------- 0.8.6 B5: the page behind the drawer follows the uploads ----------
  // Files that landed change what the page behind the drawer shows
  // (the file table, the version-folder cards of a type layer, the
  // top-bar usage). That used to need F5. Once the queue has gone
  // quiet — and, for a long queue, at most every 20 s meanwhile —
  // the page re-reads itself: browse.js swaps in the server's fresh
  // file table + usage (C.refreshListing), jfrog.js re-reads the
  // layer's cards (C.refreshLayerPage). One thing a swap cannot do
  // is turn an EMPTY-state page into a table (the markup differs):
  // then the page reloads — at once if the drawer is folded away,
  // otherwise when it is (the drawer carries the user's next step).
  var listingDirty = false;
  var listingBusy = false;
  var listingAt = 0;
  var reloadWanted = false;
  var LISTING_MIN_GAP = 20000;
  function settleCheck() {
    if (!listingDirty || listingBusy) return;
    if (uploadsInFlight() && Date.now() - listingAt < LISTING_MIN_GAP) return;
    listingDirty = false;
    refreshPageData();
  }
  function refreshPageData() {
    listingBusy = true;
    listingAt = Date.now();
    var jobs = [];
    if (C.refreshListing) jobs.push(C.refreshListing()); else reloadWanted = true;
    if (C.refreshLayerPage) jobs.push(C.refreshLayerPage());
    Promise.all(jobs).then(function (res) {
      if (res.indexOf("structure") >= 0) reloadWanted = true;
    }, function () {}).then(function () {
      listingBusy = false;
      applyReload();
      if (listingDirty && !uploadsInFlight()) settleCheck();
    });
  }
  // The reload goes through C.autoReload (app.js), which holds it
  // back while the user is typing, has a dialog or this drawer
  // open, or has boxes ticked (the drawer-open case used to be
  // checked here alone). Held back, it is remembered there and
  // carried out by the next beat (the 60 s unfinished-uploads poll
  // below, or any other page script's beat) once the page is quiet.
  function applyReload() {
    if (!reloadWanted || uploadsInFlight()) return;
    if (C.autoReload("empty-listing", function () { reloadWanted = false; }, 0)) return;
  }
  // A reload would cut the files still on their way (and the
  // browser would ask «leave?»): while any are, it waits.
  C.addBusyProbe(function () { return uploadsInFlight() ? "上传" : ""; });

  // ---------- enqueue + batch precheck ----------
  function pendingByTarget(target) {
    for (var i = 0; i < items.length; i++) {
      var it = items[i];
      if (it.target !== target) continue;
      if (isTerminal(it.state)) continue;
      return it;
    }
    return null;
  }
  function blockAsQueueDuplicate(it) {
    it.state = "blocked";
    it.row.classList.add("is-blocked");
    setCap(it, "danger", "已拦截");
    setStage(it, "队列中已有同名项，不会重复上传");
  }
  function newItem(file, relPath, target) {
    return {
      id: nextId++, file: file, relPath: relPath, target: target,
      state: "prechecking", frac: 0, overwrite: false, dupOf: 0,
      group: "", folderBlock: false
    };
  }
  // topFolderOf: the top segment of a queue-relative path — the
  // folder a picked/dropped file belongs to (#11 grouping key).
  // Loose files (no "/") have no group.
  function topFolderOf(relPath) {
    var i = String(relPath).indexOf("/");
    return i > 0 ? relPath.slice(0, i) : "";
  }
  // Folder names present on disk in the CURRENT directory, read
  // from the server-rendered DOM: the entry-table rows (depth
  // ≥ 3 pages; browse.html stamps data-name / data-dir on
  // directory rows) AND the folder cards (depth 0–2 pages render
  // folders as #br-cards [data-card]; since 第二批 #4 the publish
  // page's version folders live only in its cards — #anon-cards
  // [data-name] for anonymous readers, #jfrog-detail
  // article[data-folder] when logged in). This DOM union is the
  // FALLBACK; the authoritative source is the /api/list fetch in
  // fetchDiskFolderNames below. Keys are lower-cased (F, Windows
  // 口径); the value keeps the on-disk spelling for the notice.
  function domFolderNames() {
    var names = {};
    document.querySelectorAll(
      "#entries .frow[data-dir], #br-cards [data-card], #anon-cards .vf-card[data-name], #jfrog-detail article[data-folder]"
    ).forEach(function (r) {
      var n = r.getAttribute("data-name") || r.getAttribute("data-folder");
      if (n) names[n.toLowerCase()] = n;
    });
    return names;
  }
  // The current directory's REAL folder list, from the same
  // list interface the page itself reads (GET /api/list — the
  // JSON twin of the browse page): every dir entry's name,
  // independent of how this page happens to render folders
  // (cards or rows) and of the publish page's file table (which
  // batch 2 / ui-diff #4 stops listing version folders in, so
  // no DOM source may be relied on). A failed fetch falls back
  // to the DOM union — never worse than the pre-fix behavior.
  // Keys lower-cased, values the on-disk spelling (F).
  function fetchDiskFolderNames() {
    return C.getJSON("/api/list?path=" + encodeURIComponent(baseDir)).then(function (r) {
      var names = {};
      (r.entries || []).forEach(function (e) { if (e.dir && e.name) names[String(e.name).toLowerCase()] = e.name; });
      return names;
    }).catch(function () { return domFolderNames(); });
  }
  // A folder name is taken in the queue while any non-terminal
  // entry targets the folder itself or a path under it — folder
  // blocks included (they hold the name until removed). Compared
  // case-insensitively (F).
  function queueFolderTaken(name) {
    var dirTarget = ((baseDir ? baseDir + "/" : "") + name).toLowerCase();
    for (var i = 0; i < items.length; i++) {
      var it = items[i];
      if (isTerminal(it.state) && !it.folderBlock) continue;
      var tg = String(it.target).toLowerCase();
      if (tg === dirTarget || tg.indexOf(dirTarget + "/") === 0) return true;
    }
    return false;
  }
  // addFolderBlock records ONE blocked pseudo-item for a whole
  // intercepted folder (#11): it renders as the group header
  // (folder icon, 已拦截 capsule, the reason), counts as one
  // queue item, holds no reservation and never uploads; 移出队列
  // removes it like any blocked item.
  function addFolderBlock(name, list, why) {
    var total = 0;
    list.forEach(function (bf) { total += bf.file.size; });
    var it = newItem({ name: name, size: total }, name, (baseDir ? baseDir + "/" : "") + name);
    it.group = name;
    it.folderBlock = true;
    it.memberCount = list.length;
    it.state = "blocked";
    items.push(it);
    var gel = ensureGroupEl(name);
    gel.classList.add("is-blocked");
    it.row = gel;
    it.capSlot = gel.querySelector(".qgroup-head .cap-slot");
    it.stageEl = gel.querySelector(".qgroup-head .stg");
    it.actsEl = gel.querySelector(".qgroup-head .acts");
    setCap(it, "danger", "已拦截");
    setStage(it, why);
    return it;
  }
  function enqueueBatch(batch) {
    if (!batch.length) return;
    if (cfg.frozen) {
      C.toast("所属类型层已冻结（已封版 / 封版中 / 封版异常），不能上传", { error: true });
      return;
    }
    // #11 fix batch: the same-name check must consult the
    // directory's REAL folder list (the /api/list interface),
    // not only this page's rendered rows — resolve it first,
    // then enqueue. The whole partition + enqueue below stays
    // synchronous once the names land, and the queue-side check
    // (queueFolderTaken) re-reads live items at that moment, so
    // overlapping batches cannot slip a duplicate past each
    // other. A batch of loose files only has no folder to check
    // and skips the round trip.
    var hasFolder = batch.some(function (bf) { return !!topFolderOf(bf.relPath); });
    if (!hasFolder) { enqueueBatchResolved(batch, {}); return; }
    fetchDiskFolderNames().then(function (diskDirs) {
      enqueueBatchResolved(batch, diskDirs);
    });
  }
  function enqueueBatchResolved(batch, diskDirs) {
    if (q2.state === "offer") { q2.state = ""; renderQ2(); }
    // #11: partition the batch by top folder. A folder whose name
    // is already taken — on disk in this directory, or by a live
    // queue entry at/under its target — is intercepted AS A
    // WHOLE (one blocked pseudo-item per folder): never merged
    // into the existing folder, never mixed in file by file.
    // Loose files and files of untaken folders flow on unchanged.
    // F (第二批): every name comparison is case-insensitive; two
    // folders of ONE batch that differ only in case are one
    // folder on the server's file system, so the later one is
    // intercepted too.
    var parts = {};
    var order = [];
    var admissible = [];
    batch.forEach(function (bf) {
      var g = topFolderOf(bf.relPath);
      bf.group = g;
      if (g) {
        if (!parts[g]) { parts[g] = []; order.push(g); }
        parts[g].push(bf);
      } else {
        admissible.push(bf);
      }
    });
    var batchCase = {};
    order.forEach(function (g) {
      var key = g.toLowerCase();
      var why = "";
      var onDisk = diskDirs[key];
      if (onDisk) {
        why = "与本目录已有的文件夹「" + onDisk + "」同名" + (onDisk !== g ? "（只差大小写，按同名处理）" : "") +
          "。不会合并，也不会覆盖；要往这个文件夹里加文件，请打开它再上传，或给新文件夹改个名。";
      } else if (queueFolderTaken(g)) {
        why = "队列中已有同名文件夹「" + g + "」在传（不区分大小写）。不会合并，也不会覆盖；等它传完或移出队列后再添加。";
      } else if (batchCase[key] && batchCase[key] !== g) {
        why = "与同一批里的文件夹「" + batchCase[key] + "」只差大小写，按同名处理。不会合并，也不会覆盖；请给其中一个改名后再加入。";
      }
      if (why) {
        addFolderBlock(g, parts[g], why);
      } else {
        batchCase[key] = g;
        parts[g].forEach(function (bf) { admissible.push(bf); });
      }
    });
    batch = admissible;
    var fresh = [];
    batch.forEach(function (bf) {
      var target = (baseDir ? baseDir + "/" : "") + bf.relPath;
      var it = newItem(bf.file, bf.relPath, target);
      it.group = bf.group || "";
      var dup = pendingByTarget(target);
      if (dup) it.dupOf = dup.id;
      items.push(it);
      fresh.push(it);
      addRow(it);
      setStage(it, "预检中…");
    });
    openDrawer();
    renderHead();
    if (!fresh.length) return; // the whole batch was folder blocks
    var targets = fresh.filter(function (it) { return !it.dupOf; })
      .map(function (it) { return it.target; });
    postJSON("/api/upload/precheck", { targets: targets }).then(function (resp) {
      var byTarget = {};
      (resp.items || []).forEach(function (pi) { byTarget[pi.target] = pi; });
      fresh.forEach(function (it) {
        if (it.dupOf) { blockAsQueueDuplicate(it); return; }
        var pi = byTarget[it.target];
        if (!pi) {
          it.state = "queued";
          it.holdStart = true;
          setStage(it, "排队中");
          return;
        }
        if (pi.state === "blocked") {
          it.state = "blocked";
          it.row.classList.add("is-blocked");
          setCap(it, "danger", "已拦截");
          setStage(it, pi.conflict || "与已有内容冲突，不会上传");
        } else if (pi.state === "replaceable") {
          it.state = "waiting-confirm";
          setCap(it, "pending", "待确认替换");
          setStage(it, "目标已存在，等整批确认是否替换");
        } else {
          it.state = "queued";
          it.holdStart = true;
          setStage(it, "排队中");
        }
      });
      renderR4();
      var toStart = fresh.filter(function (it) { return it.state === "queued"; });
      reserveFor(toStart).then(function () { pump(); renderHead(); });
      renderHead();
    }).catch(function () {
      // Precheck unavailable: direct queueing; the complete-time
      // target_exists path still protects existing files.
      var toStart = [];
      fresh.forEach(function (it) {
        if (it.dupOf) { blockAsQueueDuplicate(it); return; }
        if (it.state === "prechecking") {
          it.state = "queued";
          it.holdStart = true;
          setStage(it, "排队中");
          toStart.push(it);
        }
      });
      reserveFor(toStart).then(function () { pump(); renderHead(); });
      renderHead();
    });
  }

  // ---------- leave prompt (§0.6 Q3) ----------
  function uploadsInFlight() {
    for (var i = 0; i < items.length; i++) {
      var s = items[i].state;
      if (s === "prechecking" || s === "queued" || s === "hashing" || s === "uploading") return true;
    }
    return false;
  }
  window.addEventListener("beforeunload", function (e) {
    if (!uploadsInFlight()) return undefined;
    e.preventDefault();
    e.returnValue = LEAVE_MSG;
    return LEAVE_MSG;
  });

  // ---------- Q3: unfinished uploads ----------
  var unf = [];          // sessions shown (live queue items excluded)
  var unfMsg = {};       // upload_id -> mismatch / error notice
  var unfBusy = {};      // upload_id -> "核对校验值 xx%"
  var resuming = {};     // upload_id -> true once handed to the queue
  function liveUploadIds() {
    var ids = {};
    items.forEach(function (it) {
      if (!isTerminal(it.state)) {
        if (it.uploadId) ids[it.uploadId] = 1;
        if (it.resumeId) ids[it.resumeId] = 1;
      }
    });
    return ids;
  }
  function loadUnfinished() {
    return postJSON("/api/upload/unfinished", {}).then(function (r) {
      var live = liveUploadIds();
      unf = (r.sessions || []).filter(function (s) { return !live[s.upload_id] && !resuming[s.upload_id]; });
      renderUnfinished();
      renderPill();
      renderHead();
    }).catch(function () { /* capsule keeps its last state */ });
  }
  var unfSoon = null;
  function refreshUnfinishedSoon() {
    clearTimeout(unfSoon);
    unfSoon = setTimeout(loadUnfinished, 1500);
  }
  setInterval(function () {
    if (document.hidden) return;
    if (C.hasPendingReload()) C.flushPendingReload(); // beat for a held-back reload (see applyReload)
    loadUnfinished();
  }, UNF_POLL_MS);
  document.addEventListener("visibilitychange", function () { if (!document.hidden) loadUnfinished(); });
  function versionFolderOf(target) {
    var segs = String(target).split("/");
    return segs.length >= 5 ? segs.slice(0, 4).join("/") : segs.slice(0, -1).join("/");
  }
  function relForHere(target) {
    var pre = baseDir ? baseDir + "/" : "";
    return pre && target.slice(0, pre.length) === pre ? target.slice(pre.length) : target;
  }
  function renderPill() {
    var n = unf.length;
    pill.hidden = !n || drawerOpen;
    pill.classList.toggle("is-stacked", !fab.hidden);
    var t = document.getElementById("unf-pill-text");
    if (t) t.textContent = "有 " + n + " 个文件未传完";
    pill.setAttribute("aria-label", "有 " + n + " 个文件未传完，打开上传抽屉");
  }
  pill.addEventListener("click", function () {
    if (!unf.length) return;
    var here = baseDir && unf.some(function (s) { return s.target.slice(0, baseDir.length + 1) === baseDir + "/"; });
    if (here) { openDrawer(); focusUnfinished(); return; }
    // §0.6: the capsule leads to the version-folder page's drawer.
    window.location.href = "/browse/" + encPath(versionFolderOf(unf[0].target)) + "#unfinished";
  });
  function focusUnfinished() {
    if (unfEl.hidden) return;
    unfEl.scrollIntoView({ block: "nearest" });
    var first = unfEl.querySelector("button");
    if (first) first.focus();
  }
  function renderUnfinished() {
    if (!unf.length) { unfEl.hidden = true; unfEl.innerHTML = ""; return; }
    unfEl.hidden = false;
    var html = '<div class="unf-head"><b>未传完的文件 · ' + unf.length + " 个</b>" +
      '<span class="muted t12">浏览器不能自动找回原文件：续传时请重新选择同一个文件，大小和校验值一致才会从断点继续。</span></div>';
    unf.forEach(function (s) {
      var id = s.upload_id;
      var name = String(s.target).split("/").pop();
      var pct = s.total_chunks ? Math.round(s.received / s.total_chunks * 100) : 0;
      var busy = unfBusy[id];
      html += '<div class="qitem unf-row" data-unf="' + esc(id) + '">' +
        '<span class="tile tile-sm" data-tone="' + (s.resumable ? "pending" : "danger") + '">' + ICON.pause + "</span>" +
        '<span class="nm"><span class="ellipsis">' + esc(name) + "</span>" +
        capHTML(s.resumable ? "pending" : "danger", s.resumable ? "未传完" : "不能续传") + "</span>" +
        '<span class="acts">' +
        (s.resumable && !busy ? '<button type="button" class="btn btn-sm" data-unf-resume="' + esc(id) + '">' + ICON.retry + "续传</button>" : "") +
        (!busy ? '<button type="button" class="btn btn-sm btn-ghost" data-unf-abort="' + esc(id) + '">放弃</button>' : "") +
        "</span>" +
        '<span class="ds">' + esc(s.target) + " · " + C.fmtSize(s.size) + " · 已传 " + s.received + "/" + s.total_chunks + " 块（" + pct + "%）" +
        (C.fmtTime(s.last_active) ? " · 最近活动 " + esc(C.fmtTime(s.last_active)) : "") + "</span>" +
        (!s.resumable ? '<span class="why">' + ICON.alert + "<span>" + esc(s.reason || "这个会话已不能续传") + "，只能放弃后重新上传。</span></span>" : "") +
        (busy ? '<span class="why unf-busy"><span class="spin-dot"></span><span data-unf-busy>' + esc(busy) + "</span></span>" : "") +
        (unfMsg[id] ? '<span class="why" data-unf-msg>' + ICON.alert + "<span>" + esc(unfMsg[id]) + "</span></span>" : "") +
        "</div>";
    });
    unfEl.innerHTML = html;
  }
  function unfById(id) {
    for (var i = 0; i < unf.length; i++) if (unf[i].upload_id === id) return unf[i];
    return null;
  }
  unfEl.addEventListener("click", function (e) {
    var r = e.target.closest && e.target.closest("[data-unf-resume]");
    var a = e.target.closest && e.target.closest("[data-unf-abort]");
    if (r) pickForResume(unfById(r.getAttribute("data-unf-resume")));
    else if (a) abandonSession(unfById(a.getAttribute("data-unf-abort")));
  });
  function pickForResume(s) {
    if (!s || !s.resumable) return;
    var input = document.createElement("input");
    input.type = "file";
    input.hidden = true;
    input.setAttribute("data-unf-input", s.upload_id);
    document.body.appendChild(input);
    input.addEventListener("change", function () {
      var f = input.files && input.files[0];
      input.remove();
      if (f) verifyAndResume(s, f);
    });
    input.click();
  }
  // Contract §2.4: the picked file must match the session record
  // on BOTH size and sha256 before any chunk is sent.
  function verifyAndResume(s, file) {
    var id = s.upload_id;
    delete unfMsg[id];
    if (file.size !== s.size) {
      unfMsg[id] = "所选文件与未完成记录不符（大小不同：所选 " + C.fmtSize(file.size) + " / 记录 " + C.fmtSize(s.size) + "），已中止本次续传。";
      renderUnfinished();
      return;
    }
    unfBusy[id] = "核对校验值 0%";
    renderUnfinished();
    hashFile(file, function (frac) {
      unfBusy[id] = "核对校验值 " + Math.round(frac * 100) + "%";
      var el = unfEl.querySelector('[data-unf="' + id + '"] [data-unf-busy]');
      if (el) el.textContent = unfBusy[id];
    }).then(function (sha) {
      delete unfBusy[id];
      if (String(sha).toLowerCase() !== String(s.sha256 || "").toLowerCase()) {
        unfMsg[id] = "所选文件与未完成记录不符（校验值不同），已中止本次续传。";
        renderUnfinished();
        return;
      }
      resuming[id] = true;
      unf = unf.filter(function (x) { return x.upload_id !== id; });
      renderUnfinished();
      var it = newItem(file, relForHere(s.target), s.target);
      it.sha = sha;
      it.resumeId = id;
      it.state = "queued";
      it.holdStart = false;
      items.push(it);
      addRow(it);
      setStage(it, "大小与校验值一致，从断点续传");
      renderHead();
      pump();
    }, function () {
      delete unfBusy[id];
      unfMsg[id] = "读取所选文件失败，已中止本次续传。";
      renderUnfinished();
    });
  }
  function abandonSession(s) {
    if (!s) return;
    var name = String(s.target).split("/").pop();
    C.confirm({
      title: "放弃「" + name + "」的未完成上传？",
      lead: "已传的部分会被丢弃，为它预留的空间随之释放。之后要上传这个文件需要从头开始。",
      confirmText: "放弃",
      danger: true
    }).then(function (ok) {
      if (!ok) return;
      postJSON("/api/upload/abort", { upload_id: s.upload_id }).then(function () {
        try { localStorage.removeItem(lsKey(s.target, s.size)); } catch (e) {}
        C.toast("已放弃「" + name + "」");
        loadUnfinished();
      }).catch(function (err) {
        if (code(err) === "session_not_found") { loadUnfinished(); return; }
        C.toast("放弃失败：" + err.message, { error: true });
      });
    });
  }

  // ---------- Q2: seal → upload to JFrog, from the drawer ----------
  var q2 = { state: "", msg: "", plan: null, sel: {}, passed: {}, notes: {}, mms: {}, busy: {}, fileCount: 0, started: 0 };
  function layerHref() { return "/browse/" + encPath(cfg.layer || ""); }
  function q2Eligible() {
    return !!cfg.layer && !!cfg.typeValid && cfg.layerState === "unsealed" && !cfg.frozen && (cfg.depth || 0) >= 3;
  }
  function checkQ2() {
    if (q2.state || !q2Eligible()) return;
    var c = counts();
    if (!c.done || c.active || c.queued || c.waiting || c.failed) return;
    q2.state = "offer";
    q2.msg = "";
    renderQ2();
  }
  function renderQ2() {
    if (!q2.state) { nextEl.hidden = true; nextEl.innerHTML = ""; return; }
    nextEl.hidden = false;
    var c = counts();
    var name = cfg.layerName || "";
    var html = "";
    var msg = q2.msg ? '<p class="msg err">' + ICON.alert + "<span>" + esc(q2.msg) + "</span></p>" : "";
    if (q2.state === "offer") {
      var notUp = c.blocked + c.skipped + c.cancelled;
      html = '<div class="seal-done fade-in" data-tone="sealed"><div class="art">' + ICON.check + "</div>" +
        '<h3 class="t17 semibold">已全部上传。现在封版吗？</h3>' +
        "<p>" + c.done + " 个文件已上传并记录校验值。封版会锁定整个「" + esc(name) + "」类型层（其下全部版本文件夹），封版后才能上传到 JFrog。" +
        (notUp ? "另有 " + notUp + " 项没有上传（已拦截 / 未替换 / 已取消）。" : "") + "</p>" + msg +
        '<div class="row"><button type="button" class="btn btn-primary" id="ud-seal">' + ICON.lock + "封版</button>" +
        '<button type="button" class="btn btn-ghost btn-sm" id="ud-seal-later">稍后再说</button></div></div>';
    } else if (q2.state === "sealing") {
      html = '<div class="seal-done" data-tone="progress"><div class="art"><span class="spin-dot" style="width:28px;height:28px;border-width:3px"></span></div>' +
        '<h3 class="t17 semibold">正在封版</h3><p class="num" id="ud-seal-n">' + esc(q2.progressText || "计算全部版本文件夹的校验值…") + "</p>" +
        '<div class="prog' + (q2.progressFrac == null ? " is-indeterminate" : "") + '" id="ud-seal-bar" style="width:260px;--v:' + (q2.progressFrac || 0) + '"><i></i></div>' +
        "<p>期间本层不能修改，页面可以照常浏览。</p></div>";
    } else if (q2.state === "sealed" || q2.state === "plan" || q2.state === "starting") {
      html = '<div class="seal-done" data-tone="sealed"><div class="art">' + ICON.lock + "</div>" +
        '<h3 class="t17 semibold">已封版</h3><p>「' + esc(name) + "」已锁定" + (q2.fileCount ? "：" + q2.fileCount + " 个文件" : "") +
        "。下一步上传到 JFrog，勾选已按远端检查结果预设。</p></div>" +
        // 0.8.6 B3: the seal result's warm heads-up, text as received.
        (q2.sidecarWarning ? C.warmBarHTML(q2.sidecarWarning) : "") + msg + q2PlanHTML();
    } else if (q2.state === "started") {
      html = '<div class="seal-done" data-tone="uploaded"><div class="art">' + ICON.up + "</div>" +
        '<h3 class="t17 semibold">已发起上传到 JFrog</h3><p>' + q2.started + " 个版本文件夹已开始上传。进度、拦截和重试都在发布页。</p>" +
        '<a class="btn btn-primary" id="ud-goto-publish" href="' + esc(layerHref()) + '">去发布页查看进度</a></div>';
    }
    nextEl.innerHTML = html;
    var lock = nextEl.querySelector(".lockmark");
    if (lock) requestAnimationFrame(function () { requestAnimationFrame(function () { lock.classList.add("is-closed"); }); });
    wireQ2();
  }
  function q2RowState(f) {
    if (q2.passed[f.name]) return { dis: false, preset: true, why: "重新检查已通过：远端已清理，可以上传", tone: "primary" };
    if (!f.valid) return { dis: true, why: f.invalid_reason || "不可上传" };
    switch (f.precheck) {
      case "empty": return { dis: false, preset: true, why: "远端为空，可以上传" };
      case "resume": return { dis: false, preset: true, why: "远端已有部分文件且一致，将续传缺失文件" };
      case "consistent": return { dis: true, why: "已上传，远端与清单一致" };
      case "blocked":
        // 「需先清理远端」 counts ONLY 不一致 + 清单外: remote-missing files refill on upload
        // and never justify a cleanup demand.
        return { dis: true, why: q2.notes[f.name] || ("需先清理远端：" + C.mmCleanLabel(C.mmCounts(q2.mms[f.name] || f.mismatches || []))), recheck: true, blocked: true };
      case "undetermined":
        return { dis: true, why: q2.notes[f.name] || ("远端查询失败，无法判定" + (f.precheck_note ? "（" + f.precheck_note + "）" : "")), recheck: true };
      default: return { dis: false, preset: false, why: "" };
    }
  }
  var Q2_MM_CAP = 50;
  function q2PlanHTML() {
    var plan = q2.plan;
    if (!plan) {
      if (q2.loading) return '<div class="pre"><span class="spin-dot"></span>正在读取上传计划与远端预检…</div>';
      return '<div class="row"><button type="button" class="btn btn-sm" id="ud-plan-retry">' + ICON.refresh + "重新读取计划</button></div>";
    }
    var html = '<div class="q2-list" role="group" aria-label="选择要上传到 JFrog 的版本文件夹">';
    (plan.folders || []).forEach(function (f) {
      var st = q2RowState(f);
      if (!(f.name in q2.sel)) q2.sel[f.name] = !!st.preset;
      if (st.preset && q2.passed[f.name]) q2.sel[f.name] = true;
      var checked = !st.dis && q2.sel[f.name];
      var mms = q2.mms[f.name] || f.mismatches || [];
      html += '<div class="q2-row' + (st.blocked ? " is-blocked" : "") + '" data-q2-folder="' + esc(f.name) + '">' +
        '<label class="check-label"><span class="check"><input type="checkbox" class="ud-jf" value="' + esc(f.name) + '"' +
        (st.dis ? " disabled" : "") + (checked ? " checked" : "") + ">" +
        '<svg class="ck" viewBox="0 0 22 22"><rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6"/><path class="ck-mark" d="M6 11.5l3.5 3.5L16 8"/></svg></span>' +
        '<span class="q2-name">' + esc(f.name) + "</span></label>" +
        '<span class="q2-facts">' + f.file_count + " 个文件 · " + esc(C.fmtSize(f.total_bytes)) + "</span>" +
        '<p class="q2-why' + (st.dis ? " is-off" : "") + '">' + esc(st.why) + "</p>" +
        (st.recheck ? '<div class="row"><button type="button" class="btn btn-sm" data-q2-recheck="' + esc(f.name) + '"' + (q2.busy[f.name] ? " disabled aria-busy=\"true\"" : "") + ">" +
          (q2.busy[f.name] ? '<span class="busy-ring"></span>正在检查…' : ICON.refresh + "重新检查") + "</button></div>" : "") +
        // 第二批：明细区头部的口径说明（只出现一次）与三类用词。
        (st.blocked && mms.length ? '<details class="detail"><summary>' + ICON.chev + "明细：" + esc(C.mmLabel(C.mmCounts(mms))) + "</summary>" +
          C.mmLegendHTML() + '<div class="grp1"><ul>' +
          mms.slice(0, Q2_MM_CAP).map(function (m) {
            return '<li><span class="mono">' + esc(m.rel) + "</span>" +
              '<span class="muted">' + esc((C.MM_TITLES[m.kind] || "") + (m.detail ? (C.MM_TITLES[m.kind] ? " · " : "") + m.detail : "")) + "</span></li>";
          }).join("") + (mms.length > Q2_MM_CAP ? '<li class="muted">…还有 ' + (mms.length - Q2_MM_CAP) + " 个，完整明细见发布页</li>" : "") +
          "</ul></div></details>" : "") +
        "</div>";
    });
    (plan.empty_folders || []).forEach(function (n) {
      html += '<div class="q2-row"><label class="check-label"><span class="check"><input type="checkbox" class="ud-jf" value="' + esc(n) + '" disabled>' +
        '<svg class="ck" viewBox="0 0 22 22"><rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6"/><path class="ck-mark" d="M6 11.5l3.5 3.5L16 8"/></svg></span>' +
        '<span class="q2-name">' + esc(n) + '</span></label><p class="q2-why is-off">空文件夹，不上传</p></div>';
    });
    html += "</div>";
    var sel = q2Selected();
    var files = 0, bytes = 0;
    sel.forEach(function (f) { files += f.file_count || 0; bytes += f.total_bytes || 0; });
    html += '<div class="q2-foot"><span class="grow t13">' + (sel.length
      ? "将上传 " + sel.length + " 个版本文件夹 · " + files + " 个文件 · " + esc(C.fmtSize(bytes))
      : "没有勾选可上传的版本文件夹") + "</span>" +
      '<button type="button" class="btn btn-primary" id="ud-jfrog-go"' + (sel.length && q2.state !== "starting" ? "" : " disabled") + ">" +
      (q2.state === "starting" ? '<span class="busy-ring"></span>正在发起…' : ICON.up + "上传到 JFrog") + "</button></div>";
    return html;
  }
  function q2Selected() {
    var plan = q2.plan;
    if (!plan) return [];
    return (plan.folders || []).filter(function (f) { return !q2RowState(f).dis && q2.sel[f.name]; });
  }
  function wireQ2() {
    var b = nextEl.querySelector("#ud-seal");
    if (b) b.addEventListener("click", startSeal);
    var later = nextEl.querySelector("#ud-seal-later");
    if (later) later.addEventListener("click", function () { q2.state = "dismissed"; nextEl.hidden = true; nextEl.innerHTML = ""; });
    var rp = nextEl.querySelector("#ud-plan-retry");
    if (rp) rp.addEventListener("click", function () { loadPlan(); });
    nextEl.querySelectorAll(".ud-jf").forEach(function (cb) {
      cb.addEventListener("change", function () { q2.sel[cb.value] = cb.checked; renderQ2(); });
    });
    nextEl.querySelectorAll("[data-q2-recheck]").forEach(function (rb) {
      rb.addEventListener("click", function () { q2Recheck(rb.getAttribute("data-q2-recheck")); });
    });
    var go = nextEl.querySelector("#ud-jfrog-go");
    if (go) go.addEventListener("click", startJFrog);
  }
  function startSeal() {
    if (cfg.depth === 3) {
      // Layer (publish) page: its own seal flow reloads with
      // #upload and opens the JFrog sheet with the same presets.
      var hero = document.getElementById("btn-seal");
      if (hero) { hero.click(); return; }
    }
    C.confirm({
      title: "封版整个类型层「" + (cfg.layerName || "") + "」？",
      level: 2,
      cons: [
        "将全量计算本层全部版本文件夹的校验值，生成一份总清单并锁定本层",
        "封版后本层下禁止上传、覆盖和删除（解封后才可改动）",
        "类型层根目录下的散落文件也会进清单并冻结，但不会上传到 JFrog"
      ],
      confirmText: "封版"
    }).then(function (ok) {
      if (!ok) return;
      q2.state = "sealing";
      q2.msg = "";
      q2.progressText = "";
      q2.progressFrac = null;
      renderQ2();
      C.api("/api/seal", { path: cfg.layer }).then(function (t) {
        pollSeal(t.task_id);
      }).catch(function (err) {
        q2.state = "offer";
        q2.msg = "封版失败：" + err.message;
        renderQ2();
      });
    });
  }
  function pollSeal(id) {
    C.api("/api/seal/status", { task_id: id }).then(function (t) {
      if (t.state === "running") {
        var done = typeof t.done_files === "number" ? t.done_files : t.hashed_files;
        var total = typeof t.total_files === "number" ? t.total_files : t.file_count;
        if (typeof done === "number" && typeof total === "number" && total > 0) {
          q2.progressText = "计算校验值 " + done + " / " + total;
          q2.progressFrac = Math.min(1, done / total);
          var n = document.getElementById("ud-seal-n");
          var bar = document.getElementById("ud-seal-bar");
          if (n) n.textContent = q2.progressText;
          if (bar) { bar.classList.remove("is-indeterminate"); bar.style.setProperty("--v", String(q2.progressFrac)); }
        }
        setTimeout(function () { pollSeal(id); }, 1000);
        return;
      }
      if (t.state === "failed") {
        q2.state = "offer";
        q2.msg = "封版没有完成：" + (t.error || "未知错误");
        renderQ2();
        return;
      }
      q2.state = "sealed";
      q2.fileCount = t.file_count || 0;
      q2.sidecarWarning = t.sidecar_warning || "";
      markPageSealed();
      C.toast("已封版：" + (cfg.layerName || "") + (q2.fileCount ? " · " + q2.fileCount + " 个文件" : ""));
      renderQ2();
      loadPlan();
    }).catch(function (err) {
      q2.state = "offer";
      q2.msg = "查询封版进度失败：" + err.message;
      renderQ2();
    });
  }
  // After a seal from the drawer this page is read-only (V2/F9):
  // hide the write entries and switch the banner without a reload
  // (a reload would drop the drawer and its next step). #2: the
  // single 「上传」 menu button hides as a whole.
  function markPageSealed() {
    cfg.frozen = true;
    cfg.layerState = "sealed";
    ["btn-upload", "btn-pick-files", "btn-pick-dir", "btn-mkdir"].forEach(function (id) {
      var el = document.getElementById(id);
      if (!el) return;
      var wrap = id === "btn-upload" && el.closest(".upload-wrap");
      (wrap || el).hidden = true;
    });
    document.querySelectorAll("[data-del-path]").forEach(function (el) { el.hidden = true; });
    var zone = document.getElementById("drop-zone");
    if (zone) zone.remove();
    var bn = document.getElementById("seal-banner");
    if (bn) {
      bn.setAttribute("data-tone", "sealed");
      bn.setAttribute("data-state", "sealed");
      var ico = bn.querySelector("svg.i, .spin-dot");
      if (ico) ico.outerHTML = '<svg class="i" viewBox="0 0 24 24"><rect x="5" y="10.5" width="14" height="9.5" rx="2"/><path d="M8 10.5V8a4 4 0 0 1 8 0v2.5"/></svg>';
      var p = bn.querySelector("p");
      if (p) p.innerHTML = "所属类型层「" + esc(cfg.layerName || "") + "」<b>已封版</b>：本层已封版，解封后才能修改；整层删除在「更多」里。";
    }
  }
  function loadPlan(keepMsg) {
    q2.msg = keepMsg || "";
    q2.plan = null;
    q2.loading = true;
    q2.state = "sealed";
    renderQ2();
    C.api("/api/jfrog/plan", { path: cfg.layer }).then(function (plan) {
      q2.loading = false;
      q2.plan = plan;
      q2.sel = {};
      q2.state = "plan";
      renderQ2();
    }).catch(function (err) {
      q2.loading = false;
      q2.msg = "读取上传计划失败：" + err.message;
      renderQ2();
    });
  }
  function q2Recheck(folder) {
    if (q2.busy[folder]) return;
    q2.busy[folder] = true;
    renderQ2();
    C.api("/api/jfrog/recheck", { path: cfg.layer, folder: folder }).then(function (r) {
      delete q2.busy[folder];
      var rc = r.recheck || {};
      if (rc.passed) {
        q2.passed[folder] = true;
        q2.sel[folder] = true;
        delete q2.notes[folder];
      } else {
        q2.mms[folder] = rc.mismatches || q2.mms[folder] || [];
        // Three-class wording; the
        // 「请先清理远端」 demand appears only when 不一致/清单外
        // remain — a purely-missing remainder refills on upload.
        var cc = C.mmCounts(q2.mms[folder]);
        var lbl = C.mmLabel(cc);
        q2.notes[folder] = "重新检查未通过：" + (lbl || "远端仍与清单不符") +
          (cc.different + cc.extra > 0 ? "，请先清理远端" : "");
      }
      renderQ2();
    }).catch(function (err) {
      delete q2.busy[folder];
      q2.notes[folder] = "重新检查失败：" + err.message;
      renderQ2();
    });
  }
  function startJFrog() {
    var sel = q2Selected();
    if (!sel.length || !q2.plan) return;
    q2.state = "starting";
    q2.msg = "";
    renderQ2();
    C.api("/api/jfrog/upload", { path: cfg.layer, folders: sel.map(function (f) { return f.name; }), plan_digest: q2.plan.plan_digest || "" })
      .then(function () {
        q2.state = "started";
        q2.started = sel.length;
        renderQ2();
      }).catch(function (err) {
        q2.state = "plan";
        if (code(err) === "plan_expired") {
          loadPlan("上传计划已过期（模板、清单或分组已变化），已重新读取，请再确认一次。");
          return;
        }
        q2.msg = "发起上传失败：" + err.message;
        renderQ2();
      });
  }

  // ---------- pickers ----------
  var fileInput = document.getElementById("file-input");
  var dirInput = document.getElementById("dir-input");
  if (fileInput) {
    fileInput.addEventListener("change", function () {
      var batch = [];
      for (var i = 0; i < fileInput.files.length; i++) {
        batch.push({ file: fileInput.files[i], relPath: fileInput.files[i].name });
      }
      fileInput.value = "";
      enqueueBatch(batch);
    });
  }
  if (dirInput) {
    dirInput.addEventListener("change", function () {
      var batch = [];
      for (var i = 0; i < dirInput.files.length; i++) {
        var f = dirInput.files[i];
        batch.push({ file: f, relPath: f.webkitRelativePath || f.name });
      }
      dirInput.value = "";
      enqueueBatch(batch);
    });
  }

  // ---------- full-page drag & drop (writable pages only) ----------
  var zone = document.getElementById("drop-zone");
  if (zone) {
    var dragDepth = 0;
    window.addEventListener("dragenter", function (e) {
      if (cfg.frozen) return;
      e.preventDefault();
      dragDepth++;
      zone.classList.add("is-on");
      zone.setAttribute("aria-hidden", "false");
    });
    window.addEventListener("dragover", function (e) { if (!cfg.frozen) e.preventDefault(); });
    window.addEventListener("dragleave", function () {
      dragDepth = Math.max(0, dragDepth - 1);
      if (!dragDepth) {
        zone.classList.remove("is-on");
        zone.setAttribute("aria-hidden", "true");
      }
    });
    window.addEventListener("drop", function (e) {
      if (cfg.frozen) return;
      e.preventDefault();
      dragDepth = 0;
      zone.classList.remove("is-on");
      zone.setAttribute("aria-hidden", "true");
      var itemsDt = e.dataTransfer && e.dataTransfer.items;
      if (!itemsDt) return;
      var pending = [];
      var entries = [];
      for (var i = 0; i < itemsDt.length; i++) {
        var entry = itemsDt[i].webkitGetAsEntry && itemsDt[i].webkitGetAsEntry();
        if (entry) entries.push(entry);
      }
      var walkDone = 0;
      function finishWalk() {
        walkDone++;
        if (walkDone >= entries.length) enqueueBatch(pending);
      }
      if (!entries.length) {
        var files = e.dataTransfer.files || [];
        for (var j = 0; j < files.length; j++) pending.push({ file: files[j], relPath: files[j].name });
        enqueueBatch(pending);
        return;
      }
      entries.forEach(function (en) {
        traverse(en, "", pending, finishWalk);
      });
    });
  }
  function traverse(entry, prefix, out, done) {
    if (entry.isFile) {
      entry.file(function (f) {
        out.push({ file: f, relPath: prefix + entry.name });
        done();
      }, done);
    } else if (entry.isDirectory) {
      var reader = entry.createReader();
      var all = [];
      var readBatch = function () {
        reader.readEntries(function (entries) {
          if (!entries.length) {
            if (!all.length) { done(); return; }
            var n = 0;
            all.forEach(function (en) {
              traverse(en, prefix + entry.name + "/", out, function () {
                n++;
                if (n >= all.length) done();
              });
            });
            return;
          }
          entries.forEach(function (en) { all.push(en); });
          readBatch();
        }, done);
      };
      readBatch();
    } else {
      done();
    }
  }

  // ---------- start: unfinished list; #unfinished opens the drawer ----------
  loadUnfinished().then(function () {
    if (window.location.hash !== "#unfinished") return;
    try { history.replaceState(null, "", window.location.pathname + window.location.search); } catch (e) {}
    if (unf.length) { openDrawer(); focusUnfinished(); }
  });
})();
