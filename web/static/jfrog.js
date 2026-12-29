// jfrog.js — type-layer publish page (0.8.2 UI batch, page 1:
// contract §1 over the M2 flow; prototype v2 publish.*).
//
// Owns, on the type-layer page:
//   - P1 hero stats (version-folder / file counts and size come
//     from POST /api/seal/layer-status — the seal-manifest view,
//     never from the folder_status row count: §0.5 H1 item 5);
//   - P2 step bar (step ④ completes ONLY on
//     layer_summary_key === "all_uploaded", §0.5 last part);
//   - P3 version-folder cards (grid-3) from folder_status, each
//     with exactly ONE main status capsule and the entry the
//     decision assigns to its status (§1.3 「重新检查」 decision):
//       需先清理远端 / 有清单外文件 / 失败（无法判定） → 重新检查
//       失败（可重试） / 已停止（可续传） / 已中断  → 重试此文件夹
//       可上传（重新检查已通过）                → 上传此文件夹
//     plus the not-in-manifest card (no buttons), the
//     local-missing note, and the read-only History fold;
//   - P4 JFrog sheet (glass, non-modal): full plan with the
//     precheck verdicts and preset selection → upload → task
//     progress / stop;
//   - P5 single primary: 「上传到 JFrog」 (relabelled
//     「查看上传进度」 while a task runs).
//
// 0.8.3 第二批 (prototype publish, components.md §5/§6/§7):
//   - #3 every live card carries a check box (top left), the
//     section head carries the selection bar （已选 n / 可选 m ·
//     全选可上传的） and — with ≥2 folders blocked — the
//     「复制给 JFrog 管理员」 button; the card selection presets
//     the sheet's plan selection (the plan precheck still decides
//     what CAN be ticked there);
//   - #16 an unsealed layer's cards: check box disabled, capsule
//     「未封版」, the line 「不能勾选：封版后才能选择」, and a card
//     with an earlier result says its manifest is void;
//   - #6 the closable first-visit hint under the step bar;
//   - #4 the version folders left the file table, so the card is
//     now the parent-listing row: its footer carries the version
//     folder delete entry (unsealed layers only, §2.3 token flow);
//   - C a folder in the 「等待上传」 phase shows a waiting line,
//     never the spinning indeterminate bar;
//   - the remote-check vocabulary is 不一致 / 清单外 / 远端缺失
//     (app.js MM_TITLES), with the one-line legend at the head
//     of every detail area.
//
// Recheck: one in-flight recheck per folder (manual + auto share
// the guard); auto recheck every 30s while the page is in the
// foreground for the cards whose entry is 「重新检查」, backing
// off 30→60→120→240→300s when a round fails or changes nothing;
// a manual recheck resets it. History and not-in-manifest
// folders are NEVER rechecked (§0.5 item 6).
//
// Card buttons (retry / upload this folder) take a LIGHT plan
// first (H3: plan_digest is mandatory) and resend once on
// plan_expired; the first upload always goes through the full
// plan in the sheet (§1.3 confirm-batch note).
(function () {
  "use strict";
  var J = window.__VR_JFROG__ || {};
  var C = window.VRC || (window.VRC = {});
  var layer = J.layer || "";
  var resultEl = document.getElementById("jfrog-result");
  var gridEl = document.getElementById("jfrog-detail");
  var latestEl = document.getElementById("pv-latest");
  var oldEl = document.getElementById("pv-old");
  var oldBox = document.getElementById("pv-old-box");
  var oldTitle = document.getElementById("pv-old-title");
  if (!resultEl || !gridEl || !latestEl || !oldEl || !layer) return;
  var selBar = document.getElementById("sel-bar");
  var copySlot = document.getElementById("sec-copy-slot");
  var lastTaskEl = document.getElementById("jfrog-lasttask");
  var foldEl = document.getElementById("history-fold");
  var foldTitle = document.getElementById("history-title");
  var foldList = document.getElementById("history-list");
  var startBtn = document.getElementById("btn-jfrog");
  var startText = document.getElementById("btn-jfrog-text");
  var sumCap = document.getElementById("sum-cap");
  var banner7c = document.getElementById("banner-7c");
  var sheet = document.getElementById("jfrog-sheet");
  var scrim = document.getElementById("jfrog-scrim");
  var shBody = document.getElementById("jsh-body");
  var shFoot = document.getElementById("jsh-foot");
  var shSub = document.getElementById("jsh-sub");
  var shCap = document.getElementById("jsh-cap");
  var shTitle = document.getElementById("jsh-title");
  var reducedMotion = !!(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);

  var TASK_TEXT = {
    running: "进行中",
    done: "完成：全部版本文件夹已上传",
    done_with_extras: "完成（远端有清单外文件）",
    partial: "部分完成",
    failed: "失败",
    stopped: "已停止",
    interrupted: "已中断（服务重启）",
    cancelled: "已取消"
  };
  var TERMINAL = { done: 1, done_with_extras: 1, partial: 1, failed: 1, stopped: 1, interrupted: 1, cancelled: 1 };
  var PRECHECK_TEXT = {
    empty: "远端为空，可以上传",
    consistent: "已上传，远端与清单一致",
    resume: "远端已有部分文件且一致，将续传缺失文件",
    blocked: "需先清理远端（明细见页面卡片）",
    undetermined: "远端查询失败，无法判定",
    // 0.8.6 B1: the server's precheck_note (with x/y) wins when it
    // sends one; this is the fallback wording.
    preparing: "正在准备：首次补算校验值，完成后自动继续预检"
  };
  var OUTCOME_TEXT = {
    uploaded: "已上传", blocked: "需先清理远端", failed: "失败",
    undetermined: "失败（无法判定）", has_extras: "已上传（有清单外文件）",
    interrupted: "已中断", stopped: "已停止（可续传）"
  };
  // ---------- folder status: stable keys (0.8.3 第三批尾批, f78adf3) ----------
  // folder_status rows carry `status_key` (stable English key)
  // and `status_text` (display text) next to the old Chinese
  // `status`, which goes away once the UI has switched. Every
  // decision below matches status_key; what the user reads is
  // status_text. Key table (server): extra 有清单外文件 ·
  // uploaded 已上传 · not_uploaded 未上传 · blocked 需先清理远端 ·
  // failed_retry 失败（可重试） · recheck_ok 可上传（重新检查已通过） ·
  // stopped 已停止（可续传） · stale 待重传 · uploaded_old 已上传到旧路径 ·
  // in_progress 进行中 · not_uploadable 不可上传; history stays j-history.
  // NOT in the key table, so still matched by their display text
  // (kept exactly as before, read from status_text || status):
  // 失败（无法判定） and 已中断 (outcome words), 可上传 / 将续传
  // (precheck capsule states), and the active-phase words
  // (等待上传 / 预检中 / 上传中 / 核对中 / 封版中 — active_phase gets
  // no key in this release).
  function statusKey(fs) { return (fs && fs.status_key) || ""; }
  function statusText(fs) { return (fs && fs.status_text) || ""; }
  var hasOwn = Object.prototype.hasOwnProperty;
  // byStatus(fs, byKey, byText): the value for fs's status_key,
  // else (only for the non-key states above) for its text.
  function byStatus(fs, byKey, byText) {
    var k = statusKey(fs);
    if (k && hasOwn.call(byKey, k)) return byKey[k];
    var t = statusText(fs);
    return byText && hasOwn.call(byText, t) ? byText[t] : undefined;
  }
  // Entry allocation by status (contract §1.3 decision).
  var RECHECK_STATUS = { blocked: 1, extra: 1 };
  var RECHECK_TEXT = { "失败（无法判定）": 1 };
  var RETRY_STATUS = { failed_retry: 1, stopped: 1 };
  var RETRY_TEXT = { "已中断": 1 };
  var UPLOAD_OK_KEY = "recheck_ok";
  function isUploadOk(fs) { return statusKey(fs) === UPLOAD_OK_KEY; }
  // #18 fix batch: the folder phase between a passed phase-2
  // precheck and the folder's serial upload turn (derive.go
  // PhaseWaiting). Display only — no progress bar (C).
  var PHASE_WAITING = "等待上传";
  // 收尾批 #4: the two transfer phases of a running folder
  // (active_phase words, still Chinese in this release).
  var PHASE_UPLOADING = "上传中";
  var PHASE_VERIFYING = "核对中";
  var BUSY_TIP = "同一类型层同一时间只能有一个上传任务，当前任务结束后可用";
  var AUTO_TIP = "页面在前台时每 30 秒只读检查一次；连续没变化会逐步拉长到 5 分钟；页面不在前台时暂停";
  var SUMMARY_TIP = {
    all_uploaded: "这一层的版本文件夹都已上传到 JFrog，并核对通过。",
    partial: "有的版本文件夹已上传，有的还没有。见下方卡片。",
    in_progress: "有上传任务在后台运行，卡片会实时更新。",
    needs_work: "有版本文件夹需要你处理，见下方标出的卡片。"
  };
  // G-3 / P-5（设计一致性批）：版本文件夹状态的说明与图标，按原型
  // STATUS 字典（key 见 build.py）；文字键是本站状态字符串。
  var STATUS_TIP = {
    not_uploaded: "还没有上传到 JFrog。封版后在发布页点「上传到 JFrog」。",
    uploaded: "JFrog 上的内容与封版清单一致，不需要再做什么。",
    uploaded_old: "上传过，但 JFrog 仓库路径后来改了，新路径上还没有。点「上传到 JFrog」传到新路径。",
    stale: "内容改过并重新封版了，JFrog 上还是旧的。点「上传到 JFrog」。",
    blocked: "JFrog 上这个路径的内容和本次封版不一致，本站不会删除。请 JFrog 版本管理员删掉该路径，系统会自动重新检查。",
    recheck_ok: "远端已清理。勾选后点「上传到 JFrog」。",
    stopped: "上传被停止了，已传的文件保留。再次上传时只补缺的文件。",
    failed_retry: "上传出错（网络或工具）。点「重试」会新建一个只含这个文件夹的任务。",
    extra: "上传后发现 JFrog 上多了清单外的文件。请 JFrog 版本管理员删掉清单外文件，系统会自动重新检查。"
  };
  var STATUS_TIP_TEXT = {
    "准备中": "首次上传前要补算一遍校验值，只做这一次，完成后自动继续预检和上传。",
    "预检中": "正在查 JFrog 上这个路径的现状，通常几秒钟。",
    "等待上传": "预检已通过，等空闲连接；轮到它时会先复核一次远端再传。",
    "可上传": "JFrog 上这个路径是空的，可以直接上传。",
    "将续传": "JFrog 上已有一部分且都一致（上次中断留下的），只补缺的文件。",
    "上传中": "正在上传。可以关掉面板，任务会在后台继续。",
    "核对中": "文件已传完，正在逐个核对 sha256，并整体比对一次。",
    "已中断": "上传被停止了，已传的文件保留。再次上传时只补缺的文件。",
    "失败（无法判定）": "查询 JFrog 失败，没法判断远端现状，所以没有上传。稍后点「重试」。"
  };
  var STATUS_ICON = {
    not_uploaded: "cloud-dash", uploaded: "cloud-check", uploaded_old: "cloud-old", stale: "repeat",
    blocked: "no-entry", recheck_ok: "check-circle", failed_retry: "x-circle", extra: "files-plus"
  };
  var STATUS_ICON_TEXT = { "可上传": "cloud-up", "将续传": "cloud-up", "失败（无法判定）": "x-circle" };
  // #16: while the LAYER is not sealed the card capsule names the
  // layer state (prototype capKey: unsealed / sealing), never a
  // JFrog verdict — nothing can be uploaded yet. Tips verbatim
  // from the prototype STATUS dictionary.
  function layerCap() { var st = layerState(); return st && st !== "sealed" ? C.sealInfo(st, ls && ls.unseal_mode) : null; }
  // #3 card selection (components.md §5 default-value table): the
  // statuses whose folder can be picked for upload — checked by
  // default — and, for the rest, the reason written in place.
  var PICKABLE = {
    not_uploaded: 1, stale: 1, uploaded_old: 1, recheck_ok: 1, stopped: 1, failed_retry: 1
  };
  // 可上传 / 将续传: precheck capsule states (not in the key table).
  var PICKABLE_TEXT = { "可上传": 1, "将续传": 1, "已中断": 1 };
  var NOT_PICKABLE_WHY = {
    uploaded: "已上传，远端与清单一致",
    blocked: "需先清理远端；清理好后会自动变成可勾选",
    extra: "已上传，但远端有清单外文件；清理好后会自动重新检查"
  };
  var NOT_PICKABLE_WHY_TEXT = {
    "失败（无法判定）": "远端状态无法判定；重新检查通过后会自动变成可勾选",
    "预检中": "正在检查远端…"
  };
  // 预检行胶囊（STATUS 的 j-* 组；文本与卡片状态同源）。
  var PRECHECK_CAP = {
    consistent: { tip: STATUS_TIP.uploaded, tipTitle: "已上传" },
    blocked: { tip: STATUS_TIP.blocked, tipTitle: "需先清理远端" },
    undetermined: { tip: "查询 JFrog 失败，没法判断这个文件夹的远端现状，所以不能上传。稍后重新预检。", tipTitle: "无法判定" },
    resume: { tip: STATUS_TIP_TEXT["将续传"], tipTitle: "可续传" },
    empty: { tip: STATUS_TIP.not_uploaded, tipTitle: "可上传" },
    preparing: { tip: STATUS_TIP_TEXT["准备中"], tipTitle: "准备中" }
  };
  // JFrog 任务胶囊的说明（STATUS 的 k-* 组）。
  var TASK_TIP = {
    running: "任务在后台运行，关掉面板也不影响。",
    done: "所有勾选的版本文件夹都已上传并核对通过。",
    partial: "有的版本文件夹已上传，有的被拦截或失败，见各行说明。",
    stopped: "任务被停止，已传的文件保留，之后可以续传。",
    failed: "任务没能完成，见各行原因。"
  };

  function say(text, isError) { C.say(resultEl, text, isError); }
  function api(path, obj) { return C.api(path, obj); }
  function esc(s) { return C.esc(s); }
  // #15 (0.8.3 第三批): tables / lists (history fold) use the
  // full YYYY-MM-DD HH:mm; the version-folder CARDS use
  // MM-DD HH:mm (year added when not this year). No seconds.
  function fmtTime(iso) { return C.fmtTime(iso); }
  function fmtTimeCard(iso) { return C.fmtTimeCard(iso); }
  function code(e) { return C.code(e); }
  function browseHref(rel) { return C.browseHref(rel); }
  function zipHref(rel) { return C.zipHref(rel); }

  // Icons come from the shared set (app.js VR.icon, 公共部分批).
  var ICON = {
    folder: C.icon("folder"),
    copy: C.icon("copy"),
    refresh: C.icon("refresh"),
    up: C.icon("cloud-up"),
    retry: C.icon("retry"),
    open: C.icon("open"),
    info: C.icon("info-circle", "i-sm"),
    warn: C.icon("alert-circle", "i-sm"),
    chev: C.icon("chev", "i-sm chev"),
    stop: C.icon("stop"),
    check: C.icon("check"),
    alert: C.icon("alert"),
    down: C.icon("download"),
    trash: C.icon("trash"),
    clock: C.icon("clock", "i-sm"),
    lockXs: C.icon("lock", "i-xs"),
    noEntry: C.icon("no-entry", "i-sm")
  };

  function isWaiting(fs) { return fs.active_phase === PHASE_WAITING || statusText(fs) === PHASE_WAITING; }
  // The live phase: while a task runs, the task poll (every 1.5 s)
  // is fresher than folder_status.active_phase (re-read every ~6 s).
  function phaseOf(fs) {
    var fr = running ? taskFolder(fs.name) : null;
    if (fr && !fr.outcome && fr.phase) return fr.phase;
    return fs.active_phase || "";
  }
  function isTransferring(fs) {
    var ph = phaseOf(fs);
    return ph === PHASE_UPLOADING || ph === PHASE_VERIFYING;
  }
  var STATUS_TONE = {
    uploaded: "uploaded", uploaded_old: "uploaded", // P-5: uploaded + cap-outline, not legacy
    blocked: "danger", failed_retry: "danger",
    stale: "pending", stopped: "pending",
    extra: "extra", recheck_ok: "primary", in_progress: "progress",
    not_uploaded: "idle", not_uploadable: "idle"
  };
  var STATUS_TONE_TEXT = {
    "失败（无法判定）": "danger", "已中断": "pending",
    "上传中": "progress", "核对中": "progress", "预检中": "progress", "封版中": "progress", "准备中": "progress"
  };
  function statusTone(fs) {
    if (isWaiting(fs)) return "idle";
    if (fs.active_phase) return "progress";
    return byStatus(fs, STATUS_TONE, STATUS_TONE_TEXT) || "idle";
  }
  // Capsules: the shared builder with its default icon set
  // (VR.CAP_ICONS is this page's set, moved to app.js). The third
  // argument stays a class string at the old call sites and may
  // now be an opts object ({cls, icon, tip, tipTitle}).
  function cap(tone, text, extra) {
    if (typeof extra === "string") extra = { cls: extra };
    return C.cap(tone, text, extra || {});
  }
  // Card capsule for one version folder (G-3 / P-5): tone from
  // statusTone, icon + tip from the STATUS maps, old-path folders
  // outlined. capText may carry an active-phase suffix; the tip
  // lookup keys on the bare status. #16: an unsealed / sealing /
  // abnormal LAYER overrides the JFrog status entirely.
  function statusCap(fs, capText) {
    var lc = layerCap();
    if (lc) {
      return C.cap(lc.tone, lc.text, {
        icon: lc.icon ? C.icon(lc.icon) : undefined,
        tip: lc.tip, tipTitle: lc.text
      });
    }
    if (isWaiting(fs)) {
      return C.cap("idle", PHASE_WAITING, { icon: C.icon("clock"), tip: STATUS_TIP_TEXT[PHASE_WAITING], tipTitle: PHASE_WAITING });
    }
    // 收尾批 #4: the folder being transferred (upload or verify
    // stage) reads 「上传中」 only — the stages show which part.
    if (isTransferring(fs)) {
      return C.cap("progress", PHASE_UPLOADING, { icon: '<span class="spin-dot"></span>', tip: STATUS_TIP_TEXT[PHASE_UPLOADING], tipTitle: PHASE_UPLOADING });
    }
    var opts = {};
    var ic = byStatus(fs, STATUS_ICON, STATUS_ICON_TEXT);
    if (ic) opts.icon = C.icon(ic);
    if (statusKey(fs) === "uploaded_old") opts.cls = "cap-outline";
    var tip = byStatus(fs, STATUS_TIP, STATUS_TIP_TEXT);
    if (tip) { opts.tip = tip; opts.tipTitle = statusText(fs); }
    return C.cap(statusTone(fs), capText, opts);
  }
  function taskTone(state) {
    if (state === "running") return "progress";
    if (state === "done") return "uploaded";
    if (state === "done_with_extras") return "extra";
    if (state === "failed") return "danger";
    if (state === "partial" || state === "stopped" || state === "interrupted") return "pending";
    return "idle";
  }

  // ---------- mismatch groups (C7③: capped DOM + copy-all) ----------
  var MM_CAP = 200;
  var mmStore = {};
  var mmSeq = 0;
  // 0.8.3 第二批（统一用词）：远端核对三类只用 app.js 的
  // MM_TITLES（不一致 / 清单外 / 远端缺失）；本地封版核对三类保持原名。
  var MM_TITLES = {
    different: C.MM_TITLES.different, extra: C.MM_TITLES.extra, missing: C.MM_TITLES.missing,
    local_changed: "本地被改动", local_extra: "本地多出（清单外）", local_missing: "本地缺失（清单内有）"
  };
  var MM_ORDER = ["different", "missing", "extra", "local_changed", "local_missing", "local_extra"];
  function mismatchGroups(mms) {
    if (!mms || !mms.length) return "";
    var groups = {};
    mms.forEach(function (m) {
      var k = MM_TITLES[m.kind] ? m.kind : "different";
      (groups[k] || (groups[k] = [])).push(m);
    });
    var keys = MM_ORDER.filter(function (k) { return groups[k] && groups[k].length; });
    // Remote-check lists (different / extra / missing only) get
    // the three-class label (四）; a list that
    // also carries local-seal kinds keeps the plain total.
    var mmc = C.mmCounts(mms);
    var remoteN = mmc.different + mmc.extra + mmc.missing;
    var remoteOnly = remoteN === mms.length;
    var headLabel = remoteOnly ? C.mmLabel(mmc) : mms.length + " 个文件与清单不符";
    // The legend line (decision: once per detail area, at its
    // head) — whenever the area lists any remote-check class.
    var html = '<details class="detail"><summary>' + ICON.chev + "明细：" + esc(headLabel) + '<span class="muted" style="margin-left:auto">展开查看</span></summary>' +
      (remoteN ? C.mmLegendHTML() : "") + '<div class="grp">';
    var budget = MM_CAP;
    keys.forEach(function (k) {
      var list = groups[k];
      var shown = list.slice(0, Math.max(budget, 0));
      budget -= shown.length;
      html += "<div><h4>" + esc(MM_TITLES[k]) + " " + list.length + "</h4><ul>" +
        shown.map(function (m) {
          return '<li><span class="mono">' + esc(m.rel) + "</span>" +
            (m.detail ? '<span class="muted">' + esc(m.detail) + "</span>" : "") + "</li>";
        }).join("") +
        (list.length > shown.length
          ? '<li class="muted">…本组还有 ' + (list.length - shown.length) + " 个未显示</li>"
          : "") +
        "</ul></div>";
    });
    if (mms.length > MM_CAP) {
      var id = "mm" + (++mmSeq);
      var lines = ["共 " + (remoteOnly ? C.mmLabel(mmc) : mms.length + " 个文件与清单不符") + "："];
      if (remoteN) lines.push(C.MM_LEGEND);
      keys.forEach(function (k) {
        lines.push("", MM_TITLES[k] + "（" + groups[k].length + "）：");
        groups[k].forEach(function (m) {
          lines.push("· " + m.rel + (m.detail ? "（" + m.detail + "）" : ""));
        });
      });
      mmStore[id] = lines.join("\n");
      html += '<p class="facts mm-more">共 ' + mms.length + " 个文件，仅显示前 " + MM_CAP + " 个。" +
        '<button type="button" class="btn btn-sm" data-mm-copy="' + id + '">复制全部清单</button></p>';
    }
    return html + "</div></details>";
  }
  function wireMMCopy(scope) {
    scope.querySelectorAll("[data-mm-copy]").forEach(function (b) {
      b.addEventListener("click", function () {
        C.copyText(mmStore[b.getAttribute("data-mm-copy")] || "", b);
      });
    });
  }

  // ---------- session expiry (C7④) ----------
  function sessionExpired(e) {
    if (e && e.status === 401) {
      var msg = "登录已过期，请重新登录。后台任务仍在服务器上继续运行，不会中断；重新登录后回到本页即可看到最新状态。";
      say(msg, true);
      var n = document.getElementById("jsh-session");
      if (n) { n.textContent = msg; n.hidden = false; }
      return true;
    }
    return false;
  }

  // ---------- state ----------
  var ls = null;            // last layer-status
  var lastLatest = null;    // last latest
  var lastTask = null;      // last task object seen (latest.task or status)
  var running = false;
  var sheetMode = "";       // "" | "plan" | "task"
  var lastPlan = null;

  function layerState() { return (ls && ls.state) || J.state || ""; }
  function isSealed() { return layerState() === "sealed"; }
  function liveRows(latest) {
    return ((latest && latest.folder_status) || []).filter(function (fs) {
      return !fs.history && fs.status_key !== "j-history" && !fs.not_in_manifest;
    });
  }
  function entryOf(fs) {
    if (!isSealed() || fs.local_missing) return "";
    if (isUploadOk(fs)) return "upload";
    if (byStatus(fs, RETRY_STATUS, RETRY_TEXT)) return "retry";
    if (byStatus(fs, RECHECK_STATUS, RECHECK_TEXT) || fs.blocked) return "recheck";
    return "";
  }
  function manifestFolder(name) {
    var list = (ls && ls.folders) || [];
    for (var i = 0; i < list.length; i++) if (list[i].name === name) return list[i];
    return null;
  }

  // ---------- #3 / #16 card selection ----------
  // cardSel records the user's explicit choices (name → bool);
  // an unrecorded pickable folder is checked by default. A folder
  // that turns pickable (e.g. 重新检查已通过) is auto-checked
  // (components.md §5: 「由禁用自动变成可勾并自动勾上」).
  var cardSel = {};
  var prevPickable = {};
  function pickState(fs) {
    var st = layerState();
    if (st === "unsealed") return { dis: true, why: "封版后才能选择" };
    if (st === "sealing") return { dis: true, why: "正在封版，封版完成后才能选择" };
    if (st !== "sealed") return { dis: true, why: "封版异常，校验通过后才能选择" };
    // 收尾批 #2: a folder that needs remote cleanup (status_key
    // blocked, or a blocked object on the row) is never ticked and
    // never tickable — also while a task runs, even when the task
    // carried it (its precheck blocked it); 「全选」 skips it because
    // it is disabled. Checked before the running lock so the card
    // keeps saying why.
    if (statusKey(fs) === "blocked" || fs.blocked) return { dis: true, why: NOT_PICKABLE_WHY.blocked };
    if (running) return { dis: true, why: "", locked: true };
    if (fs.local_missing) return { dis: true, why: "本地文件夹缺失，与封版清单不一致" };
    if (byStatus(fs, PICKABLE, PICKABLE_TEXT)) return { dis: false, why: "" };
    return { dis: true, why: byStatus(fs, NOT_PICKABLE_WHY, NOT_PICKABLE_WHY_TEXT) || "当前状态不能上传" };
  }
  function isPicked(fs, ps) {
    // While a task runs every box is disabled; the folders the
    // task carries stay ticked (faded), the rest unticked.
    if (ps.locked) return !!taskFolder(fs.name);
    if (ps.dis) return false;
    return cardSel[fs.name] !== false;
  }
  function trackPickable(live) {
    live.forEach(function (fs) {
      var now = !pickState(fs).dis;
      if (now && prevPickable[fs.name] === false) cardSel[fs.name] = true;
      prevPickable[fs.name] = now;
    });
  }
  // The names ticked for upload: what 「完成并发布」 sends for a
  // sealed layer.
  function pickedNames() {
    return liveRows(lastLatest).filter(function (fs) {
      var ps = pickState(fs);
      return !ps.dis && isPicked(fs, ps);
    }).map(function (fs) { return fs.name; });
  }
  // What 「完成并发布」 sends for an unsealed layer. The server refuses
  // the whole request for one folder it cannot upload, so those stay
  // out: empty folders never enter the seal manifest, and the name
  // rule is jfrog.JFrogForbiddenChars plus control/format characters.
  function unsealedNames() {
    var out = { names: [], skipped: [] };
    liveRows(lastLatest).forEach(function (fs) {
      var mf = manifestFolder(fs.name);
      if (!mf || !mf.file_count) out.skipped.push(fs.name + "（空文件夹）");
      else if (/[;%#{}()[\] \p{Cc}\p{Cf}\u2028\u2029]/u.test(fs.name)) out.skipped.push(fs.name + "（名字含 JFrog 不允许的字符）");
      else out.names.push(fs.name);
    });
    return out;
  }
  function renderSelBar(live) {
    if (!selBar) return;
    var can = 0, n = 0;
    live.forEach(function (fs) {
      var ps = pickState(fs);
      if (!ps.dis) { can++; if (isPicked(fs, ps)) n++; }
    });
    selBar.innerHTML = can
      ? '<span class="num">已选 ' + n + " / 可选 " + can + "</span>" +
        '<label class="check-label">' + C.check('id="sel-all"' + (n === can ? " checked" : "")) + "全选可上传的</label>"
      : "";
    if (C.syncOneClick) C.syncOneClick();
  }
  gridEl.addEventListener("change", function (e) {
    var cb = e.target;
    if (!cb || !cb.classList || !cb.classList.contains("vf-pick")) return;
    cardSel[cb.value] = cb.checked;
    // 0.8.6 pre-tag check 3: the box's "as rendered" value follows
    // the user's choice. A card redrawn while un-ticked is rendered
    // unchecked, so ticking it back to the default would otherwise
    // read as a deviation (checked !== defaultChecked) in the generic
    // pageBusy box rule and keep the page busy. What an un-tick
    // costs is carried by cardSel and the busy probe below, which
    // fall back as soon as the box is ticked again.
    cb.defaultChecked = cb.checked;
    var art = cb.closest("article");
    if (art) art.classList.toggle("is-picked", cb.checked);
    renderSelBar(liveRows(lastLatest));
  });
  if (selBar) selBar.addEventListener("change", function (e) {
    if (!e.target || e.target.id !== "sel-all") return;
    var on = e.target.checked;
    liveRows(lastLatest).forEach(function (fs) { if (!pickState(fs).dis) cardSel[fs.name] = on; });
    gridEl.querySelectorAll("input.vf-pick:not(:disabled)").forEach(function (cb) {
      cb.checked = on;
      cb.defaultChecked = on; // see the card change handler above
      var a = cb.closest("article");
      if (a) a.classList.toggle("is-picked", on);
    });
    renderSelBar(liveRows(lastLatest));
    // The bar was re-rendered: keep keyboard focus on 「全选」.
    var sa = document.getElementById("sel-all");
    if (sa) sa.focus();
  });

  // ---------- recheck (manual + auto) ----------
  var recheckInFlight = {};
  function recheckOne(name) {
    if (recheckInFlight[name]) return Promise.resolve(false);
    recheckInFlight[name] = true;
    return api("/api/jfrog/recheck", { path: layer, folder: name })
      .then(function () { return true; })
      .finally(function () { delete recheckInFlight[name]; });
  }
  var auto = { delay: 30000, timer: null, nextAt: 0, busy: false, names: [] };
  function statusSig(latest) {
    return liveRows(latest).map(function (fs) { return fs.name + "=" + statusKey(fs) + "/" + statusText(fs); }).join("|");
  }
  function scheduleAuto(names) {
    auto.names = names;
    clearTimeout(auto.timer);
    if (!names.length || running) { auto.nextAt = 0; return; }
    auto.nextAt = Date.now() + auto.delay;
    auto.timer = setTimeout(runAuto, auto.delay);
  }
  function runAuto() {
    if (document.hidden) { scheduleAuto(auto.names); return; }
    var names = auto.names.slice();
    var before = statusSig(lastLatest);
    var failed = false;
    auto.busy = true;
    tickAuto();
    var chain = Promise.resolve();
    names.forEach(function (name) {
      chain = chain.then(function () {
        return recheckOne(name).catch(function (e) {
          // History / not-in-manifest folders are never in the
          // list; a race with a deletion answers
          // folder_not_in_manifest — stay silent (§0.5 item 6).
          if (code(e) === "folder_not_in_manifest") return;
          if (sessionExpired(e)) return;
          failed = true;
        });
      });
    });
    chain.then(function () { return loadLatest(); }).then(function () {
      auto.busy = false;
      var changed = statusSig(lastLatest) !== before;
      auto.delay = (failed || !changed) ? Math.min(auto.delay * 2, 300000) : 30000;
      scheduleAuto(auto.names);
    });
  }
  function autoText() {
    if (auto.busy) return "正在自动检查…";
    if (document.hidden) return "自动检查已暂停";
    if (!auto.nextAt) return "";
    var left = Math.max(0, Math.round((auto.nextAt - Date.now()) / 1000));
    var m = Math.floor(left / 60), s = left % 60;
    return m + ":" + (s < 10 ? "0" : "") + s + " 后自动检查";
  }
  function tickAuto() {
    var t = autoText();
    document.querySelectorAll("[data-auto-for]").forEach(function (el) { el.textContent = t; });
  }
  setInterval(tickAuto, 1000);
  document.addEventListener("visibilitychange", tickAuto);

  function recheck(folder) {
    if (recheckInFlight[folder]) {
      say("「" + folder + "」正在检查中，请稍候");
      return;
    }
    auto.delay = 30000; // a manual recheck resets the backoff
    say("正在重新检查 " + folder + " …");
    recheckOne(folder).then(function (ran) {
      if (!ran) return;
      say("重新检查完成");
      return loadLatest();
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      if (code(e) === "folder_not_in_manifest") { loadLatest(); return; }
      say("重新检查失败：" + e.message, true);
    });
  }

  // ---------- hero + steps ----------
  function renderHero() {
    if (!ls) return;
    var sealed = ls.state === "sealed";
    var nf = document.getElementById("stat-folders");
    if (nf && ls.folders) {
      nf.textContent = String(ls.folders.length);
      nf.removeAttribute("data-count-of");
    }
    // E (第二批): the unit 「个」 sits OUTSIDE #stat-files in the
    // template, so only the number is written here.
    var files = document.getElementById("stat-files");
    if (files && typeof ls.file_count === "number") files.textContent = String(ls.file_count);
    var size = document.getElementById("stat-size");
    if (size && typeof ls.total_size === "number") size.textContent = C.fmtSize(ls.total_size);
    var by = document.getElementById("stat-sealed-by");
    if (by && sealed) {
      // §13.9 item 2 (backend walkthrough risk 4 + N-7): the
      // span's visible text is the sealer's NAME, so the hover
      // follows the §13.9 shape — data-tip-title carries the
      // name, the body is 「登录名 · IP · 时间」 without
      // repeating the name. The sealer's IP is not frozen on
      // the seal record, so the body carries login · time only
      // (IP gap registered in the roadmap). The name is sourced
      // from the API's sealed_by_name (template value, then
      // login, as fallbacks).
      var nm = ls.sealed_by_name || J.sealedBy;
      by.setAttribute("data-tip-title", nm);
      var tipParts = [ls.sealed_by, fmtTime(ls.sealed_at)].filter(function (v, i, a) {
        return v && a.indexOf(v) === i;
      });
      by.setAttribute("data-tip", tipParts.join(" · "));
    }
    var sha = document.getElementById("hd-sha");
    if (sha && ls.manifest_sha256) {
      sha.textContent = ls.manifest_sha256.slice(0, 8) + "…" + ls.manifest_sha256.slice(-4);
      sha.setAttribute("title", ls.manifest_sha256);
    }
    var root = document.getElementById("hd-root");
    if (root && typeof ls.root_file_count === "number") root.textContent = String(ls.root_file_count);
  }
  var heroMore = document.getElementById("hero-more");
  var heroDetail = document.getElementById("hero-detail");
  if (heroMore && heroDetail) {
    heroMore.addEventListener("toggle", function () { heroDetail.hidden = !heroMore.open; });
  }

  // ---------- #6 first-visit hint ----------
  // Shown by the template's inline check (no flash for people who
  // closed it); closing remembers it and fades out (motion #21,
  // 140ms exit), then focus moves to the current step so it does
  // not drop on <body>.
  var HINT_KEY = "vr-hint-publish-first";
  var hintEl = document.getElementById("first-hint");
  var hintX = document.getElementById("hint-x");
  if (hintEl && hintX) {
    hintX.addEventListener("click", function () {
      try { localStorage.setItem(HINT_KEY, "1"); } catch (e) {}
      var target = document.querySelector('#layer-steps .step[aria-current="step"]') ||
        document.querySelector("#layer-steps .step");
      function gone() {
        hintEl.hidden = true;
        if (target) target.focus();
      }
      if (hintEl.animate && !reducedMotion) {
        var a = hintEl.animate([{ opacity: 1 }, { opacity: 0 }], { duration: 140, easing: "cubic-bezier(.4,0,1,1)" });
        a.onfinish = gone;
      } else {
        gone();
      }
    });
  }

  function setStep(li, state, hint, tip) {
    var n = li.querySelector(".n");
    if (li.getAttribute("data-state") !== state || !li.hasAttribute("data-seen")) {
      li.setAttribute("data-state", state);
      var idx = String(Array.prototype.indexOf.call(li.parentNode.children, li) + 1);
      n.innerHTML = state === "done" ? ICON.check : state === "partial" ? ICON.alert : idx;
      li.setAttribute("data-seen", "1");
    }
    li.querySelector(".hint").textContent = hint;
    li.setAttribute("data-tip-title", li.querySelector(".lbl").textContent);
    if (tip) li.setAttribute("data-tip", tip); else li.removeAttribute("data-tip");
    li.removeAttribute("aria-current");
  }
  function updateSteps(latest) {
    var steps = document.getElementById("layer-steps");
    if (!steps) return;
    var st = layerState();
    // 「完成并发布」已经走过封版：不等下一次读取本层状态，第 2 步就算做完。
    var sealed = st === "sealed" || (publishing() && pipe.stage !== "sealing");
    var live = liveRows(latest);
    var n = ls && ls.folders ? ls.folders.length : live.length;
    var task = latest.task || null;
    var li = {};
    steps.querySelectorAll(".step").forEach(function (x) { li[x.getAttribute("data-step")] = x; });
    var hasFolders = n > 0 || live.length > 0;
    setStep(li.upload, hasFolders ? "done" : "current",
      hasFolders ? n + " 个版本文件夹" : "把版本文件夹放进本层",
      hasFolders ? "本层共 " + n + " 个版本文件夹" : "还没有版本文件夹");
    // §13.9 item 3 (risk 4): the sealer's name comes from the
    // API's sealed_by_name; the template global is only the
    // fallback for legacy records that froze no name.
    var sealTip = sealed ? "封版人 " + [ls && (ls.sealed_by_name || J.sealedBy), ls && ls.sealed_by, J.sealedAt].filter(Boolean).join(" · ") : "还没有封版";
    var sealState = sealed ? "done" : st === "abnormal" ? "partial" : (st === "sealing" || hasFolders) ? "current" : "todo";
    // N-03(a): an unfinished step's hover says
    // 「尚未完成」 plus what to do next, worded per step.
    var sealTip2 = st === "abnormal" ? "内容与封版清单不一致，请校验完整性"
      : sealState === "todo" ? "尚未完成：把版本文件夹放进本层后，整层封版生成一份清单"
      : sealTip;
    setStep(li.seal, sealState,
      sealed ? (J.sealedAt || "已封版") : st === "sealing" ? "封版中" : st === "abnormal" ? "封版异常" : "整层一份清单",
      sealTip2);
    // 开发验证是线下的事，本站不知道结果：它不拦上传，也从不当作「当前这一步」，
    // 传完后只画空心勾（data-optional），不和真正做完的步骤混在一起。
    var ph = stripInfo(latest);
    setStep(li.verify, ph.phase === "done" || (sealed && task) ? "done" : "todo",
      sealed ? "可选，本站不记录" : "可选，不影响上传",
      sealed ? "可以通知开发来验证。本站不记录验证结果，也不会因此拦住上传"
        : "尚未完成：封版后通知开发验证（仅提示，不强制）");
    li.verify.setAttribute("data-optional", "");
    var s4, h4;
    if (ph.phase === "done") { s4 = "done"; h4 = "全部已上传"; }
    else if (ph.phase === "running") { s4 = "current"; h4 = "进行中"; }
    else if (ph.phase === "attention") { s4 = "partial"; h4 = "已上传 " + ph.ok + " / " + ph.total; }
    else if (ph.phase === "ready") { s4 = "current"; h4 = ph.ok ? "已上传 " + ph.ok + " / " + ph.total : ph.can ? "可以开始" : "没有能上传的"; }
    else { s4 = "todo"; h4 = "封版后可用"; }
    // N-03(b): once the layer is 全部已上传，
    // the step's hover names the completer — the initiator of
    // the task that made the last folder uploaded; several
    // contributing tasks read 「完成人 X 等 N 人」 and the hover
    // lists every initiator (latest.upload_completion, computed
    // server-side). Before completion the hover falls back to
    // the latest task's initiator, and a todo step follows
    // N-03(a): 「尚未完成」 + the next action.
    var who4;
    var comp = latest.upload_completion || null;
    if (s4 === "done" && comp && comp.completer_name) {
      who4 = comp.initiator_count > 1
        ? "完成人 " + comp.completer_name + " 等 " + comp.initiator_count + " 人（全部发起人：" + (comp.initiator_names || []).join("、") + "）"
        : "完成人 " + [comp.completer_name, comp.completer_login].filter(Boolean).join(" · ");
    } else if (s4 === "todo" || !task) {
      who4 = sealed ? "尚未完成：点「上传到 JFrog」把全部版本文件夹传上去" : "尚未完成：封版后可上传到 JFrog";
    } else {
      who4 = "发起人 " + [task.user_name, task.user].filter(Boolean).join(" · ");
    }
    setStep(li.jfrog, s4, h4, who4);
    var cur = steps.querySelector('.step[data-state="current"], .step[data-state="partial"]');
    if (cur) cur.setAttribute("aria-current", "step");
  }

  // 收尾批 #3 (prototype publish renderHero: t-run / t-attn):
  // the hero capsule shows ONLY
  //   - 「JFrog 进行中」 while a task runs (progress + spinner);
  //   - 「需处理」 when no task runs, the layer is sealed and at
  //     least one live folder is blocked (status_key blocked /
  //     a blocked object) — i.e. the task ended with intercepted
  //     folders;
  // and is hidden otherwise (all uploaded, nothing uploaded yet,
  // partial without blockers). The decision reads `running` and
  // status_key, never the summary text.
  var SUM_RUN = { text: "JFrog 进行中", tone: "progress", tip: SUMMARY_TIP.in_progress };
  var SUM_ATTN = { text: "需处理", tone: "pending", tip: SUMMARY_TIP.needs_work };
  function renderSummaryCap(latest) {
    if (!sumCap) return;
    var blocked = liveRows(latest).some(function (fs) { return statusKey(fs) === "blocked" || !!fs.blocked; });
    var m = running ? SUM_RUN : isSealed() && blocked ? SUM_ATTN : null;
    if (!m) {
      sumCap.hidden = true;
      sumCap.innerHTML = "";
      sumCap.removeAttribute("tabindex");
      sumCap.removeAttribute("data-tip-title");
      sumCap.removeAttribute("data-tip");
      return;
    }
    sumCap.setAttribute("data-tone", m.tone);
    sumCap.innerHTML = (m === SUM_RUN ? '<span class="spin-dot"></span>' : C.icon("alert")) + esc(m.text);
    // G-3: the capsule carries its STATUS tip (tabindex comes with it).
    sumCap.setAttribute("tabindex", "0");
    sumCap.setAttribute("data-tip-title", m.text);
    sumCap.setAttribute("data-tip", m.tip);
    sumCap.hidden = false;
  }

  // ---------- 发布条 ----------
  // 整条发布条只由一个阶段决定：标题、图标、按钮、四步、勾选条都从 stripInfo 来，
  // 不各自判断，避免互相矛盾（docs/design-system.md §4 发布条）。
  //   empty 没有版本 · unsealed 未封版 · sealing 封版中 · abnormal 封版异常 ·
  //   ready 可以上传 · running 上传中 · attention 有没传成的 · done 全部已上传
  var pipe = null; // 最近一次「完成并发布」，initOneClickPublish 写入
  function publishing() { return !!pipe && pipe.state === "publishing"; }
  function stripInfo(latest) {
    var live = liveRows(latest), st = layerState();
    var c = { phase: "", total: live.length, ok: 0, failed: 0, stopped: 0, unknown: 0, blocked: 0, extra: 0, missing: 0, stale: 0, old: 0, todo: 0, can: 0 };
    live.forEach(function (fs) {
      var k = statusKey(fs), t = statusText(fs);
      if (!pickState(fs).dis) c.can++;
      if (k === "blocked" || fs.blocked) c.blocked++;
      else if (k === "uploaded") c.ok++;
      else if (k === "extra") c.extra++;
      else if (fs.local_missing) c.missing++;
      else if (k === "failed_retry") c.failed++;
      else if (k === "stopped" || t === "已中断") c.stopped++;
      else if (t === "失败（无法判定）") c.unknown++;
      else if (k === "stale") c.stale++;
      else if (k === "uploaded_old") c.old++;
      else c.todo++;
    });
    if (st === "abnormal") c.phase = "abnormal";
    else if (st === "sealing" || (publishing() && pipe.stage === "sealing" && st !== "sealed")) c.phase = "sealing";
    else if (running || publishing()) c.phase = "running";
    else if (st !== "sealed") c.phase = c.total || (ls && ls.folders && ls.folders.length) ? "unsealed" : "empty";
    else if (c.failed + c.stopped + c.unknown + c.blocked + c.extra) c.phase = "attention";
    else if (c.total && c.ok === c.total) c.phase = "done";
    else c.phase = "ready";
    return c;
  }
  var STRIP_MARK = {
    empty: ICON.folder, unsealed: C.icon("unlock"), sealing: '<span class="busy-ring"></span>', abnormal: ICON.alert,
    ready: ICON.up, running: '<span class="busy-ring"></span>', attention: ICON.alert, done: ICON.check
  };
  // 还没到新路径上的版本，按原因分开说：传上去的内容永久保留，点之前要看得出为什么传。
  function pendingWords(c) {
    var w = [];
    if (c.todo) w.push(c.todo + " 个还没有上传");
    if (c.stale) w.push(c.stale + " 个内容改过，JFrog 上还是旧的，要重新上传");
    if (c.old) w.push(c.old + " 个只传到了旧路径，需要放到新路径时再上传");
    if (c.missing) w.push(c.missing + " 个本地文件夹缺失，不能上传");
    if (c.ok) w.push(c.ok + " 个已上传");
    return w;
  }
  // 「完成并发布」在跑、但还没读到上传任务时说什么：以流水自己的阶段为准。
  function publishingWords() {
    if (lastTask && lastTask.task_id === pipe.jfrog_task_id && TERMINAL[lastTask.state]) return ["正在发布", "上传已经结束，正在更新结果。"];
    switch (pipe.stage) {
      case "sealing": return ["正在发布", "正在校验封版清单，内容没有变才会上传。"];
      case "uploading": return ["正在上传到 JFrog", "正在读取进度。可以离开本页，任务在后台继续。"];
      case "reconciling": return ["正在发布", "正在核对上传结果。"];
      default: return ["正在发布", "正在检查 JFrog 上的现状，通常几秒钟。"];
    }
  }
  function stripWords(c, latest) {
    var task = latest.task || null;
    switch (c.phase) {
      case "empty": return ["还没有版本", "点上方「上传」，把版本文件夹放进来。"];
      case "unsealed":
        if (ls && ls.unseal_mode === "append") return ["追加解封中", "旧版本已锁定，可以加新版本。加完点「封版」；想一次做完封版和上传，点「完成并发布」。"];
        if (ls && ls.unseal_mode === "delete") return ["删除解封中", "只放开了一个版本，其他版本已锁定。处理完点「封版」。"];
        return ["还没有封版", "内容还可以修改。改完点「封版」；想一次做完封版和上传，点「完成并发布」。"];
      case "sealing": return ["正在封版", "封版期间不能修改，页面可以照常浏览。"];
      case "abnormal": return ["封版异常", "文件和封版清单对不上，先在「更多操作」里校验完整性。"];
      case "running": {
        if (!running) return publishingWords();
        var fr = (lastTask && lastTask.folders) || [];
        var over = fr.filter(function (f) { return !!f.outcome; }).length;
        return ["正在上传到 JFrog", (fr.length ? fr.length + " 个版本，已处理完 " + over + " 个。" : "") + "可以离开本页，任务在后台继续。"];
      }
      case "attention": {
        var parts = [];
        if (c.failed) parts.push(c.failed + " 个没传成，可以继续上传");
        if (c.stopped) parts.push(c.stopped + " 个没传完，继续上传只补缺的文件");
        if (c.unknown) parts.push(c.unknown + " 个查不到 JFrog 现状，要重新检查");
        if (c.blocked) parts.push(c.blocked + " 个要先请 JFrog 管理员清理远端，清理后会自动重新检查");
        if (c.extra) parts.push(c.extra + " 个已上传，但 JFrog 上有清单外的文件，要请管理员清理");
        parts = parts.concat(pendingWords(c));
        return [c.failed + c.stopped + c.unknown + c.blocked + c.extra + " 个版本需要处理", parts.join("；") + "。"];
      }
      case "done":
        return ["全部版本都已上传到 JFrog", c.total + " 个版本都和封版清单核对一致，不用再做什么。" +
          (task && TERMINAL[task.state] ? "最近一次上传：" + fmtTimeCard(task.finished_at) + (task.user_name ? "，由 " + task.user_name + " 发起。" : "。") : "")];
      default:
        if (!c.total) return ["已封版", "没有可以上传的版本。"];
        var left = c.todo + c.stale + c.old, why = pendingWords(c).join("；") + "。";
        if (!left) return ["没有可以上传的版本", why + "先在「更多操作」里校验完整性。"];
        if (c.old === left) return [c.old + " 个版本只传到了旧路径", "JFrog 仓库路径后来改过，新路径上还没有。需要放到新路径时再上传，旧路径上的会一直保留。" +
          (c.ok || c.missing ? "另有 " + pendingWords(Object.assign({}, c, { old: 0 })).join("；") + "。" : "")];
        if (c.stale === left) return [c.stale + " 个版本改过内容，要重新上传", why];
        return c.todo === c.total ? ["已封版，可以上传到 JFrog", "共 " + c.total + " 个版本。点「上传到 JFrog」先看明细再确认。"]
          : ["还有 " + left + " 个版本没有上传到 JFrog", why];
    }
  }
  // 上传中的总进度，和上传面板用同一个算法（liveProgress）。
  function renderStripProgress(phase) {
    var box = document.getElementById("strip-prog");
    if (!box) return;
    box.hidden = phase !== "running" || !running || !lastTask;
    if (box.hidden) return;
    var lp = liveProgress(lastTask), bar = box.querySelector(".prog"), pct = Math.floor((lp.frac || 0) * 100);
    var idle = lp.frac === null || lastTask.phase === "preparing";
    bar.classList.toggle("is-indeterminate", idle);
    bar.style.setProperty("--v", (lp.frac || 0).toFixed(4));
    if (idle) bar.removeAttribute("aria-valuenow"); else bar.setAttribute("aria-valuenow", String(pct));
    box.querySelector(".num").textContent = idle ? "准备中…"
      : (lp.total ? C.fmtSize(lp.bytes) + " / " + C.fmtSize(lp.total) + " · " : "") + pct + "%";
  }
  function show(id, on) {
    var el = document.getElementById(id);
    if (el) el.hidden = !on;
  }
  function renderStrip(latest) {
    var strip = document.getElementById("pub-strip");
    var t = document.getElementById("strip-title"), p = document.getElementById("strip-sub"), m = document.getElementById("strip-mark");
    if (!strip || !t || !p || !m) return;
    var c = stripInfo(latest), words = stripWords(c, latest);
    if (m.getAttribute("data-for") !== c.phase) {
      // 收起的按钮若正拿着键盘焦点，焦点移到标题，不掉回页面顶部。
      var held = strip.contains(document.activeElement) ? document.activeElement : null;
      strip.setAttribute("data-phase", c.phase);
      m.setAttribute("data-for", c.phase);
      m.innerHTML = STRIP_MARK[c.phase];
      setTimeout(function () { if (held && !held.getClientRects().length) t.focus(); }, 0);
    }
    if (t.textContent !== words[0]) t.textContent = words[0];
    if (p.textContent !== words[1]) p.textContent = words[1];
    renderStripProgress(c.phase);
    show("btn-seal", c.phase === "unsealed");
    show("btn-oneclick-publish", c.phase === "unsealed" || (c.phase === "ready" && c.can > 0));
    show("btn-jfrog", running || c.phase === "attention" || c.phase === "done" || (c.phase === "ready" && c.can > 0));
    show("btn-jfrog-record", !!(lastTask && TERMINAL[lastTask.state]) && (c.phase === "attention" || c.phase === "done"));
    show("strip-foot", c.can > 0 && (c.phase === "ready" || c.phase === "attention"));
    if (hintEl && c.phase !== "unsealed" && c.phase !== "empty") hintEl.hidden = true;
    show("vr-oneclick-bar", c.phase !== "done");
    renderPubHead(latest, c.phase);
  }
  // 上一次「完成并发布」为什么没有做成。说到下一次操作为止：
  // 之后又上传过、重新封过版或解了封，那句话就过时了，不再显示。
  var startErr = "";
  function pipeOutdated(latest) {
    var task = latest.task || null;
    // 没封版时只有「自动封版失败」的原因还有用；过了封版这一步的，或者封好后又解封的，都是旧话
    if (layerState() !== "sealed") return pipe.stage !== "sealing" || !!(ls && ls.unseal_mode);
    if (task && task.task_id !== pipe.jfrog_task_id && C.timeMs(task.created_at) > C.timeMs(pipe.created_at)) return true;
    return !!(ls && ls.sealed_at) && C.timeMs(ls.sealed_at) > C.timeMs(pipe.updated_at);
  }
  function renderPubHead(latest, phase) {
    var pill = document.getElementById("vr-pub-pill"), msg = document.getElementById("vr-pub-msg");
    if (!pill || !msg) return;
    if (running) startErr = "";
    var held = !!pipe && pipe.state === "sealed";
    var why = startErr || (pipe && (held || pipe.state === "needs_action") && !pipeOutdated(latest) ? pipe.reason || "" : "");
    if (why && !startErr && held) why += "。要上传请点「上传到 JFrog」。";
    pill.setAttribute("data-state", startErr || !held ? "needs_action" : "sealed");
    pill.textContent = startErr ? "没有启动" : held ? "没有上传" : "需要你处理";
    if (msg.textContent !== why) msg.textContent = why;
    show("vr-pub-head", !!why && phase !== "done" && phase !== "running" && phase !== "sealing");
  }

  function renderPrimary(latest) {
    if (!startBtn) return;
    var chk = latest.self_check || {}, c = stripInfo(latest);
    if (startText) {
      startText.textContent = running ? "查看上传进度" : c.phase === "done" ? "重新核对"
        : c.phase === "attention" ? (!c.can ? "查看并重新检查" : c.ok + c.failed + c.stopped + c.unknown + c.extra ? "继续上传" : "上传到 JFrog") : "上传到 JFrog";
    }
    startBtn.classList.toggle("btn-primary", c.phase !== "done");
    if (!running && chk.available === false) {
      startBtn.setAttribute("aria-disabled", "true");
      startBtn.setAttribute("data-tip", "JFrog 一键上传未就绪：" + (chk.message || chk.reason || "自检未通过"));
    } else {
      startBtn.removeAttribute("aria-disabled");
      if (c.phase === "done") startBtn.setAttribute("data-tip", "只读检查一次 JFrog 上的内容是否还和封版清单一致");
      else startBtn.removeAttribute("data-tip");
    }
  }
  // 传完后还能再打开上传面板，看耗时、速度和每个版本的结果。
  var recordBtn = document.getElementById("btn-jfrog-record");
  if (recordBtn) recordBtn.addEventListener("click", function () {
    if (!lastTask) return;
    openSheet("task");
    renderTask(lastTask);
  });

  // ---------- cards ----------
  function factsOf(fs) {
    var facts = [];
    var checked = fmtTimeCard(fs.last_checked_at);
    if (!isSealed()) {
      // #16 (prototype cardBody, unsealed): every earlier result
      // was produced under a manifest the unseal voided — say so;
      // a folder without one reads 「上次结果：无」.
      var lr = fs.last_result
        ? fs.last_result + "（依据的清单已作废）"
        : "上次结果：无";
      facts.push("<span>" + esc(lr) + "</span>");
    } else if (fs.last_result) {
      facts.push("<span>" + esc(fs.last_result) + "</span>");
    }
    // §13.9 item 4 (risk 4): name-first via last_user_name, the
    // login/IP ride the hover. Anonymous readers have the login
    // stripped server-side but keep the name (2-3/H4) — the
    // guard accepts either field so the name still renders.
    if (fs.last_user || fs.last_user_name) facts.push("<span>上次操作 " + C.who(fs.last_user_name || fs.last_user, fs.last_user, fs.last_user_ip || "", fmtTimeCard(fs.last_at)) + "</span>");
    if (checked && isSealed()) facts.push("<span>最近核对 " + esc(checked) + "</span>");
    return facts.length ? '<div class="secondary">' + facts.join("") + "</div>" : "";
  }
  function taskFolder(name) {
    var t = lastTask;
    if (!t || !t.folders) return null;
    for (var i = 0; i < t.folders.length; i++) if (t.folders[i].name === name) return t.folders[i];
    return null;
  }
  // 收尾批 #4 (prototype publish cardBody while locked): the
  // running card shows TWO stages — 上传 and 核对 — plus one line
  // 「当前文件 … · 发起 <who> <time>」. Values come only from the
  // task's FolderResult / Task; a value the server does not give
  // is not shown (a bar without a number runs indeterminate):
  //   上传  what has been sent so far, by size (liveProgress);
  //         「完成」 once verifying;
  //   核对  「等待」 while uploading; while verifying the bar runs
  //         indeterminate with no number — 收尾批口径： the
  //         server's verification is one full-snapshot compare
  //         (run.go post-upload step), it has no per-file counter
  //         to report, so no count is derived or invented here;
  //   files sent so far and the ones being sent (flyingHTML);
  //   发起  Task user_name / user + started_at (created_at as
  //         fallback).
  // runHTML is re-rendered in place on every task poll
  // (updateRunBlocks), so the bars move between card refreshes.
  function stageHTML(label, f, num, cls, colour) {
    return '<div class="stage' + (cls ? " " + cls : "") + '"><span class="k">' + label + "</span>" +
      '<div class="prog' + (f === null && cls !== "wait" && cls !== "done" ? " is-indeterminate" : "") + '"' +
      (colour || f !== null ? ' style="' + (colour ? "--_c:" + colour + ";" : "") + (f !== null ? "--v:" + f.toFixed(4) : "") + '"' : "") +
      "><i></i></div>" + '<span class="num">' + esc(num) + "</span></div>";
  }
  function runHTML(fs) {
    var fr = taskFolder(fs.name) || {};
    var t = lastTask || {};
    var verifying = phaseOf(fs) === PHASE_VERIFYING;
    var lp = liveProgress(fr);
    var up = verifying ? 1 : lp.frac;
    var vf = verifying ? null : 0;
    var upNum = verifying ? "完成" : up !== null ? Math.floor(up * 100) + "%" : "";
    var vfNum = !verifying ? "等待" : "";
    var html = '<div class="vf-stages">' +
      stageHTML("上传", up, upNum, verifying ? "done" : "") +
      stageHTML("核对", verifying ? vf : 0, vfNum, verifying ? "" : "wait", "var(--c-uploaded)") + "</div>";
    var facts = [];
    if (!verifying) {
      if (lp.count) facts.push("<span>已传完 " + lp.done + " / " + lp.count + " 个文件</span>");
      flyingOf(fr).slice(0, 2).forEach(function (f) { facts.push('<span class="vf-cur">' + flyingHTML(f) + "</span>"); });
    }
    var by = t.user_name || t.user;
    var at = fmtTimeCard(t.started_at || t.created_at);
    if (by || at) facts.push("<span>发起 " + (by ? C.who(by, t.user || "", "", at) : "") + (at ? " " + esc(at) : "") + "</span>");
    return html + (facts.length ? '<div class="secondary">' + facts.join("") + "</div>" : "");
  }
  function updateRunBlocks() {
    gridEl.querySelectorAll("[data-run-for]").forEach(function (el) {
      var name = el.getAttribute("data-run-for");
      var fs = liveRows(lastLatest).filter(function (x) { return x.name === name; })[0];
      if (fs && isTransferring(fs)) el.innerHTML = runHTML(fs);
    });
  }
  function cardHTML(fs, g) {
    var waiting = isWaiting(fs);
    var capText = waiting ? PHASE_WAITING
      : isTransferring(fs) ? PHASE_UPLOADING
      : fs.active_phase && statusText(fs) !== fs.active_phase ? statusText(fs) + "（" + fs.active_phase + "）" : statusText(fs);
    var mf = manifestFolder(fs.name);
    // The manifest folder digest's size field is `total_size`
    // (seal.FolderDigest) in BOTH the sealed record's folders and
    // the unsealed disk folders — reading `total_bytes` here was
    // the 0.8.2 「卡片大小恒显 0 B」 defect (#7, fixed 0.8.3).
    // (`total_bytes` is a different struct: the layer PLAN's
    // FolderPlan, rendered by renderPlan — do not unify.)
    var meta = mf ? mf.file_count + " 个文件 · " + C.fmtSize(mf.total_size) : "";
    var entry = entryOf(fs);
    var ps = pickState(fs);
    var picked = isPicked(fs, ps);
    // 同一份结构，两种样子：is-latest 是大卡，is-old 是一行（publish.css）。
    // 「不能勾选」的原因挂在勾选框的提示上，也写在「更多」里；本地缺失是错误，直接显示。
    var html = '<article class="vf-card jrow ' + (g.latest ? "is-latest" : "is-old") + (fs.blocked || statusKey(fs) === "blocked" ? " is-blocked" : "") + (picked ? " is-picked" : "") + '" data-folder="' + esc(fs.name) + '">' +
      "<header><span" + (ps.why ? ' data-tip-title="不能勾选" data-tip="' + esc(ps.why) + '"' : "") + ">" +
      C.check('class="vf-pick" value="' + esc(fs.name) + '" aria-label="选择「' + esc(fs.name) + '」上传到 JFrog"' +
        (ps.dis ? " disabled" : "") + (picked ? " checked" : "")) + "</span>" +
      '<span class="pv-label">' + esc(g.latest ? g.label : "") + "</span>" + statusCap(fs, capText) + "</header>" +
      '<div class="pv-id"><span class="pv-num" aria-hidden="true">' + (g.latest ? C.bigBuild(g.p) : esc(g.p.build)) + "</span><h3>" + esc(fs.name) + "</h3>" +
      (meta ? '<div class="meta">' + esc(meta) + "</div>" : "") + "</div>";
    if (fs.local_missing) {
      html += '<p class="why-off">' + ICON.warn + "<span>" + esc(ps.why || "本地文件夹缺失，与封版清单不一致") + "</span></p>";
    }
    var more = "";
    if (ps.why && !fs.local_missing) more += '<p class="why-off">' + ICON.info + "<span>不能勾选：" + esc(ps.why) + "</span></p>";
    if (fs.target_prefix) {
      more += '<div class="path"><span class="lbl">目标</span><span class="mono" data-tip="' + esc(fs.target_prefix) + '">' + esc(fs.target_prefix) + "</span>" +
        '<button type="button" class="btn btn-sm btn-ghost btn-icon" data-copy="' + esc(fs.target_prefix) + '" aria-label="复制目标路径" data-tip="复制目标路径">' + ICON.copy + "</button></div>";
    }
    more += factsOf(fs);
    var body = "";
    if (waiting) {
      // C (第二批): waiting is not transferring — a plain line,
      // never the spinning indeterminate bar.
      body += '<p class="vf-wait">' + ICON.clock + "<span>等待上传：有空闲连接时开始，开始前会先复核一次远端。</span></p>";
    } else if (isTransferring(fs)) {
      body += '<div class="vf-run" data-run-for="' + esc(fs.name) + '">' + runHTML(fs) + "</div>";
    } else if (fs.active_phase) {
      var fr = taskFolder(fs.name);
      var cnt = fr && fr.file_count && typeof fr.uploaded_count === "number"
        ? (fr.uploaded_count + (fr.skipped_count || 0)) + " / " + fr.file_count : "";
      body += '<div class="stage"><span class="k">' + esc(fs.active_phase) + '</span><div class="prog is-indeterminate"><i></i></div><span class="num">' + esc(cnt) + "</span></div>";
    }
    if (fs.blocked) {
      var b = fs.blocked;
      var target = b.target_prefix || fs.target_prefix || "";
      // Three-class counts (四）: never one summed
      // 「N 个文件不一致」 — missing files refill on upload and are
      // NOT part of what needs cleaning.
      var mmc = C.mmCounts(b.mismatches);
      var mmText = C.mmLabel(mmc);
      // 0.8.4 #2: the blocked card is folded by default — only the
      // conclusion line and 「展开明细」 show; opening the fold shows
      // the 0.8.3 block unchanged (path + counts + copy, the fixed
      // note, source / auto-check / 重新检查, the mismatch detail).
      // A <details> so Enter / Space and the open state come from
      // the platform; renderLatest's open-<details> carry-over keeps
      // a fold the user opened open across card re-renders.
      var clean = C.mmCleanLabel(mmc);
      body += '<details class="blk-fold" data-blk-fold>' +
        '<summary><span class="blk-sum">' + ICON.noEntry + '<span class="blk-t">需先清理远端' + (clean ? "：" + esc(clean) : "") + "</span></span>" +
        '<span class="blk-tog"><span class="when-closed">展开明细</span><span class="when-open">收起明细</span>' + ICON.chev + "</span></summary>" +
        '<div class="inline-block">' +
        '<div class="clean-path"><span class="mono grow" data-tip="' + esc(target) + '">' + esc(target) + "</span>" +
        '<span class="size">' + esc(mmText) + "</span>" +
        '<button type="button" class="btn btn-sm" data-copy="' + esc(target) + '">' + ICON.copy + "复制路径</button></div>" +
        '<p class="fixed-note">' + ICON.info + "<span>" + esc(b.note || "请 JFrog 版本管理员在 JFrog 上删除该路径，本站不会删除任何文件。删好后会自动重新检查。") + "</span></p>" +
        '<div class="row row-wrap recheck-row">' +
        (b.source ? '<span class="source">' + (b.source === "本站上传"
          ? '<span class="source-tag">本站上传</span>' + ((b.source_user || b.source_user_name) ? C.who(b.source_user_name || b.source_user, b.source_user, b.source_user_ip || "", fmtTimeCard(b.source_at)) : "")
          : '<span class="source-tag foreign">非本站上传</span>') + "</span>" : "") +
        '<span class="grow"></span>' +
        '<span class="auto-check num" data-auto-for="' + esc(fs.name) + '" data-tip="' + AUTO_TIP + '"></span>' +
        '<button type="button" class="btn btn-sm" data-recheck="' + esc(fs.name) + '">' + ICON.refresh + "重新检查</button></div>" +
        mismatchGroups(b.mismatches) + "</div></details>";
    }
    if (fs.failed) {
      var fi = fs.failed;
      body += '<div class="jbody">' +
        '<p class="fail-reason">' + esc(fi.reason || "上传失败") + "</p>" +
        (fi.detail
          ? '<details class="detail"><summary>' + ICON.chev + '失败详情<span class="muted" style="margin-left:auto">展开查看</span></summary>' +
            '<div class="grp1">' + (fmtTimeCard(fi.at) ? '<p class="facts" style="margin-bottom:6px">' + esc(fmtTimeCard(fi.at)) + "</p>" : "") +
            '<pre class="fail-detail" data-detail-for="' + esc(fs.name) + '"></pre></div></details>'
          : "") + "</div>";
    }
    if (isUploadOk(fs) && isSealed()) {
      body += '<div class="recheck-ok">' + ICON.check + "<span>重新检查已通过：远端已清理，可以单独上传。</span></div>";
    }
    if (body) html += '<div class="vf-body">' + body + "</div>";
    // footer: the ONE entry the status gets + open
    var act = "";
    var dis = running ? ' aria-disabled="true" data-tip="' + BUSY_TIP + '"' : "";
    if (entry === "recheck" && !fs.blocked) {
      act = '<span class="auto-check num" data-auto-for="' + esc(fs.name) + '" data-tip="' + AUTO_TIP + '"></span>' +
        '<button type="button" class="btn btn-sm btn-soft" data-recheck="' + esc(fs.name) + '">' + ICON.refresh + "重新检查</button>";
    } else if (entry === "retry") {
      act = '<button type="button" class="btn btn-sm btn-soft" data-retry="' + esc(fs.name) + '"' + dis + ">" + ICON.retry + "重试此文件夹</button>";
    } else if (entry === "upload") {
      act = '<button type="button" class="btn btn-sm btn-soft" data-retry="' + esc(fs.name) + '"' + dis + ">" + ICON.up + "上传此文件夹</button>";
    }
    // P-2（设计一致性批）：「打开」升为 btn-soft，并补「打包下载」。
    // #4（第二批）：版本文件夹不再进文件表，删除入口随父级列表移到卡片
    // 底部——未封版层出现；重新设计 v2 D7 起已封版层也出现（服务器自动
    // 解封 → 移入回收区 → 重新封版）。封版中 / 需要处理的层仍隐藏，不置灰；
    // 与常用按钮之间隔 40px（components.md §1 低调删除）。
    var lst = layerState();
    var delTip = lst === "sealed" ? "删除版本文件夹（自动解封 → 移入回收区 → 重新封版）" : "删除版本文件夹（移入回收区）";
    var del = J.admin && (lst === "unsealed" || lst === "sealed") && !running
      ? '<button type="button" class="btn btn-sm btn-del btn-icon vf-del" data-vf-del="' + esc(fs.name) + '" aria-label="删除版本文件夹「' + esc(fs.name) + '」" data-tip="' + delTip + '">' + ICON.trash + "</button>"
      : "";
    var cmpHref = "/diff?target=" + encodeURIComponent(layer + "/" + fs.name);
    // rc6 B1: 功能版本 are not compared — no conclusion, no 「与…比对」.
    var cmpBtn = isFeatureLayer() ? "" : '<a class="btn btn-sm btn-ghost" href="' + esc(cmpHref) + '">与…比对</a>';
    // rc6 B2: 「清理」 on an old 功能版本 that has a newer build of the
    // same sub-version on this site (the newest is never offered).
    var fc = J.user && !running && cleanable && cleanable[fs.name]
      ? '<button type="button" class="btn btn-sm btn-ghost" data-fclean="' + esc(fs.name) + '" data-tip="已有更新的 ' + esc(cleanable[fs.name].newer_by) + '，移入回收区（保留 7 天），JFrog 上的文件保留">' + ICON.trash + "清理</button>"
      : "";
    var zip = esc(zipHref(layer + "/" + fs.name));
    html += diffBarHTML(fs.name) + "<footer>" +
      '<a class="btn pv-dl ' + (g.latest ? "btn-primary" : "btn-sm") + '" href="' + zip + '" aria-label="打包下载 ' + esc(fs.name) + '">' + ICON.down + "打包下载</a>" +
      act + '<a class="btn btn-sm btn-ghost" href="' + esc(browseHref(layer + "/" + fs.name)) + '">打开</a>' + cmpBtn + fc + del + "</footer>" +
      (more ? '<details class="vf-more"><summary>更多' + ICON.chev + '</summary><div class="vf-more-in">' + more + "</div></details>" : "");
    return html + "</article>";
  }

  // N9-07: fetch version card diff summaries for this layer and attach to .vf-card elements.
  var diffCardsCache = {};
  function isFeatureLayer() {
    var segs = String(layer || "").split("/");
    return segs[segs.length - 1] === "功能版本";
  }
  // 0.9.4: nothing is compared by itself. A 正式版本 card says whether
  // someone compared it, and the latest result. browse.html renders the
  // same words for visitors.
  function diffBarHTML(name) {
    if (isFeatureLayer()) return "";
    var cs = diffCardsCache[name];
    if (!cs && layerState() !== "sealed") return "";
    cs = cs || {};
    var pick = esc("/diff?target=" + encodeURIComponent(layer + "/" + name));
    function link(cls, state, text) {
      return '<a class="vf-diff-bar ' + cls + '" ' + (state ? 'data-diff-state="' + state + '"' : "data-diff-note") + ' href="' + pick + '">' + esc(text) + "</a>";
    }
    if (cs.state === "pending") return '<div class="vf-diff-bar is-pending" data-diff-state="pending">正在准备比对数据</div>';
    if (cs.state === "failed") return '<div class="vf-diff-bar is-error" data-diff-state="failed">比对数据没有建成：' + esc(cs.error || "") + "</div>";
    if (cs.state === "ready" && cs.report_id) {
      var html = '<a class="vf-diff-bar" data-diff-state="ready" data-sql-change="' + (cs.sql_change_count > 0 ? "1" : "0") + '" href="/diff/' + esc(cs.report_id) + '">' +
        esc(cs.summary_text || "比对结果") + (cs.compared_at ? "（" + (cs.compared_by ? esc(cs.compared_by) + "，" : "") + esc(C.fmtTimeCard(new Date(cs.compared_at * 1000).toISOString())) + "）" : "") + "</a>";
      // The result above is an earlier one while a new comparison runs or
      // when it came to nothing.
      if (cs.job === "running") return html + link("is-pending", "", "正在重新比");
      if (cs.job) return html + link("is-error", "", "最近一次比对没有完成，上面是以前的结果，请重新比");
      if (!(cs.rules >= 2)) return html + link("is-nobase", "", "旧规则的结果，建议重新比");
      if (cs.later) return html + link("is-nobase", "", "后来多了 " + cs.later + "，可以重新比");
      if (cs.rules_changed) return html + link("is-nobase", "", "比对名单改过，可以重新比");
      return html;
    }
    if (cs.job === "running") return link("is-pending", "running", "比对中");
    if (cs.job) return link("is-error", "not_compared", "上次比对没有完成，请重新比");
    return link("is-nobase", "not_compared", "未比对");
  }
  function loadDiffCards() {
    if (!layer) return;
    C.getJSON("/api/diff/cards?layer=" + encodeURIComponent(layer))
      .then(function (d) {
        if (!d || !d.cards) return;
        diffCardsCache = d.cards;
        document.querySelectorAll('#jfrog-detail .vf-card[data-folder]').forEach(function (card) {
          var name = card.getAttribute("data-folder");
          card.querySelectorAll(".vf-diff-bar").forEach(function (el) { el.remove(); });
          var h = diffBarHTML(name);
          if (!h) return;
          var foot = card.querySelector("footer");
          if (foot) foot.insertAdjacentHTML("beforebegin", h);
        });
      })
      .catch(function () {});
  }

  function extraCardHTML(fs) {
    return '<article class="vf-card jrow is-old is-extra" data-folder="' + esc(fs.name) + '">' +
      "<header>" + cap("extra", "不在封版清单中") + "</header>" +
      '<div class="pv-id"><h3>' + esc(fs.name) + "</h3></div>" +
      '<p class="why-off">' + ICON.warn + "<span>不在封版清单中（封版后加入），不会上传</span></p></article>";
  }
  function historyRowHTML(fs) {
    var checked = fmtTime(fs.last_checked_at);
    return '<div class="hist-row" data-folder="' + esc(fs.name) + '">' +
      '<span class="hist-name">' + esc(fs.name) + "</span>" +
      '<span class="hist-result">' + esc(fs.last_result || statusText(fs)) + "</span>" +
      '<span class="hist-who">' + ((fs.last_user || fs.last_user_name) ? C.who(fs.last_user_name || fs.last_user, fs.last_user, fs.last_user_ip || "", fmtTime(fs.last_at)) : '<span class="faint">—</span>') + "</span>" +
      '<span class="hist-time">' + (checked ? "最近核对 " + esc(checked) : '<span class="faint">未核对</span>') + "</span></div>";
  }

  var prevStatus = {};
  function renderLatest(latest) {
    lastLatest = latest;
    var task = latest.task || null;
    if (task) lastTask = task;
    running = !!(task && !TERMINAL[task.state]);
    document.body.setAttribute("data-jfrog-running", running ? "1" : "0");
    var chk = latest.self_check || {};
    renderProxyNote(chk);
    if (chk.available === false) {
      say("JFrog 一键上传未就绪：" + (chk.message || chk.reason || "自检未通过"), true);
    }
    var rows = latest.folder_status || [];
    var live = liveRows(latest);
    var extras = rows.filter(function (fs) { return fs.not_in_manifest && !fs.history; });
    var hist = rows.filter(function (fs) { return fs.history || fs.status_key === "j-history"; });
    var blocked = live.filter(function (fs) { return !!fs.blocked; });

    // flip toast: a recheck turned a blocked card into upload-ok
    live.forEach(function (fs) {
      if (prevStatus[fs.name] && prevStatus[fs.name] !== UPLOAD_OK_KEY && isUploadOk(fs)) {
        C.toast(fs.name + " 远端已清理，可以上传", { icon: "check-circle", tone: "primary" });
      }
    });
    prevStatus = {};
    live.forEach(function (fs) { prevStatus[fs.name] = statusKey(fs) || statusText(fs); });
    trackPickable(live);

    // #3: ≥2 blocked live folders → 「复制给 JFrog 管理员」 in the
    // section head, next to the selection bar (History excluded).
    if (copySlot) {
      copySlot.innerHTML = blocked.length >= 2
        ? '<button type="button" class="btn btn-sm" id="btn-copy-admin" data-tip="把 ' + blocked.length + ' 个需先清理远端的路径整理好，一次发给 JFrog 管理员">' + ICON.copy + "复制给 JFrog 管理员</button>"
        : "";
    }

    // cards (keep open <details> and a focused check box across
    // re-renders)
    var openDet = {};
    gridEl.querySelectorAll("article[data-folder]").forEach(function (a) {
      openDet[a.getAttribute("data-folder")] = Array.prototype.map.call(a.querySelectorAll("details"), function (d) { return d.open; });
    });
    var ae = document.activeElement;
    var focusPick = ae && ae.classList && ae.classList.contains("vf-pick") && gridEl.contains(ae) ? ae.value : null;
    var byName = {};
    live.forEach(function (fs) { byName[fs.name] = fs; });
    var groups = C.verGroups(live.map(function (fs) { return fs.name; }), C.verOrder(document.getElementById("jfrog-detail")));
    var top = "", old = "", nOld = 0;
    groups.forEach(function (g) {
      top += cardHTML(byName[g.latest.name], { latest: true, label: g.label, p: g.latest });
      if (!g.older.length) return;
      nOld += g.older.length;
      old += '<h3 class="pv-sub">' + esc(g.label) + "</h3>" +
        g.older.map(function (p) { return cardHTML(byName[p.name], { latest: false, label: g.label, p: p }); }).join("");
    });
    if (extras.length) old += '<h3 class="pv-sub">不在封版清单中</h3>' + extras.map(extraCardHTML).join("");
    if (!top && !old) {
      top = '<div class="empty vf-empty"><div class="art" data-tone="primary">' + ICON.folder + "</div><h3>还没有版本文件夹</h3>" +
        "<p>点上方「上传」把版本文件夹放进本层，然后封版。</p></div>";
    }
    latestEl.innerHTML = top;
    oldEl.innerHTML = old;
    oldTitle.textContent = nOld ? "旧版本" : "需要处理";
    oldBox.hidden = !old && blocked.length < 2;
    gridEl.querySelectorAll("article[data-folder]").forEach(function (a) {
      var o = openDet[a.getAttribute("data-folder")];
      if (o) a.querySelectorAll("details").forEach(function (d, i) { if (o[i]) d.open = true; });
    });
    if (focusPick !== null) {
      gridEl.querySelectorAll("input.vf-pick").forEach(function (cb) { if (cb.value === focusPick) cb.focus(); });
    }
    // failure details render as TEXT (CLI output never becomes markup)
    gridEl.querySelectorAll("pre.fail-detail[data-detail-for]").forEach(function (pre) {
      var name = pre.getAttribute("data-detail-for");
      for (var i = 0; i < live.length; i++) {
        if (live[i].name === name && live[i].failed) { pre.textContent = live[i].failed.detail || ""; break; }
      }
    });
    wireMMCopy(gridEl);
    renderSelBar(live);

    // History fold: title with N, default closed, read-only rows
    if (foldEl) {
      if (hist.length) {
        foldTitle.textContent = "历史记录（已删除的文件夹）· " + hist.length + " 个";
        foldList.innerHTML = hist.map(historyRowHTML).join("");
        foldEl.hidden = false;
      } else {
        foldEl.hidden = true;
        foldList.innerHTML = "";
      }
    }
    if (banner7c) banner7c.hidden = !extras.length;

    // last-task line (terminal tasks only)
    if (lastTaskEl) {
      if (task && TERMINAL[task.state] && stripInfo(latest).phase !== "done") {
        var failText = (task.folders || []).filter(function (fr) {
          return fr.outcome === "failed" || fr.outcome === "undetermined" || fr.outcome === "interrupted";
        }).map(function (fr) { return fr.name + "：" + (fr.reason || fr.message || ""); }).join("；");
        lastTaskEl.innerHTML = '<svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 7v5l3.5 2"/></svg><span>最近任务：' +
          esc(TASK_TEXT[task.state] || task.state) + (task.message ? " — " + esc(task.message) : "") +
          (failText ? " — " + esc(failText) : "") +
          (task.user_name || task.user ? " · 发起人 " + C.who(task.user_name || task.user, task.user || "", "", "") : "") + "</span>";
        lastTaskEl.hidden = false;
      } else {
        lastTaskEl.hidden = true;
      }
    }

    renderSummaryCap(latest);
    renderPrimary(latest);
    renderStrip(latest);
    updateSteps(latest);
    scheduleAuto(live.filter(function (fs) { return entryOf(fs) === "recheck"; }).map(function (fs) { return fs.name; }));
    tickAuto();
    if (running) pollTask(task.task_id);
    if (sheetMode === "task" && lastTask) renderTask(lastTask);
  }

  // card + head buttons (delegated: cards re-render)
  document.addEventListener("click", function (e) {
    var t = e.target.closest ? e.target : null;
    if (!t) return;
    var rc = t.closest("[data-recheck]");
    if (rc && (gridEl.contains(rc) || (shBody && shBody.contains(rc)))) { recheck(rc.getAttribute("data-recheck")); return; }
    var rt = t.closest("[data-retry]");
    if (rt && gridEl.contains(rt)) {
      if (rt.getAttribute("aria-disabled") === "true") { C.toast(BUSY_TIP, { error: true }); return; }
      startLight(rt.getAttribute("data-retry"), rt);
      return;
    }
    var dv = t.closest("[data-vf-del]");
    if (dv && gridEl.contains(dv)) { deleteVersionFolder(dv, dv.getAttribute("data-vf-del")); return; }
    var ca = t.closest("#btn-copy-admin");
    if (ca) { C.copyText(adminText(liveBlockedItems()), ca); return; }
    var cs = t.closest("#btn-copy-admin-sheet");
    if (cs && lastPlan) { C.copyText(adminText(planBlockedItems(lastPlan)), cs); }
  });

  // 「复制给 JFrog 管理员」: blocked folders only (never History,
  // §0.5 item 4); ends with 「提交人：<显示名>」 (F2). items:
  // [{name, target, mismatches, source}] — from the live cards
  // (section head) or from the plan (sheet strip).
  function liveBlockedItems() {
    return liveRows(lastLatest).filter(function (fs) { return !!fs.blocked; }).map(function (fs) {
      var b = fs.blocked;
      return { name: fs.name, target: b.target_prefix || fs.target_prefix, mismatches: b.mismatches, source: b.source };
    });
  }
  function planBlockedItems(plan) {
    return (plan.folders || []).filter(function (f) { return f.precheck === "blocked"; }).map(function (f) {
      return { name: f.name, target: f.target_prefix, mismatches: f.mismatches, source: f.source };
    });
  }
  function adminText(items) {
    var lines = ["你好，麻烦在 JFrog 上删除以下路径（版本中转站上传前检查发现，远端内容和本次封版不一致）：",
      "类型层：" + layer.split("/").join(" / ")];
    items.forEach(function (it, i) {
      // The cleanup ask counts ONLY the classes that need
      // deleting （不一致 + 清单外）; remote-missing files refill
      // on upload and must not inflate the deletion request
      // (四）.
      var clean = C.mmCleanLabel(C.mmCounts(it.mismatches));
      lines.push((i + 1) + ". " + it.target + "（" + it.name + (clean ? "，" + clean : "") +
        (it.source ? "，" + (it.source === "本站上传" ? "本站上传" : "非本站上传") : "") + "）");
    });
    lines.push("删好后告诉我，我这边会重新检查再上传。");
    if (J.me) lines.push("提交人：" + J.me);
    return lines.join("\n");
  }

  // ---------- #4: version-folder delete from the card ----------
  // The card is the parent-listing row of a version folder now
  // (the file table lists loose files only), so the §2.3 token
  // flow moved here unchanged: prepare first — blockers (or a
  // missing token) show the reasons and never open the typed-name
  // confirm; only a token-bearing, blocker-free prepare opens the
  // grade-3 confirm, and the delete call returns the token.
  var BLOCK_TITLE = {
    sealed: "内容已锁定，不能删除",
    delete_blocked: "现在不能删除",
    bad_request: "不能删除"
  };
  function showBlocked(name, items, btn) {
    var codes = items.map(function (b) { return b.code; });
    var title = (codes.indexOf("sealed") >= 0 ? BLOCK_TITLE.sealed
      : codes.indexOf("bad_request") >= 0 && codes.length === 1 ? BLOCK_TITLE.bad_request
      : BLOCK_TITLE.delete_blocked) + "「" + name + "」";
    return C.confirm({
      title: title,
      cons: items.map(function (b) { return b.text; }),
      noCancel: true,
      confirmText: "知道了",
      returnFocus: btn
    });
  }
  function deleteVersionFolder(btn, name) {
    var busyToast = null;
    function endBusyToast() {
      if (busyToast) busyToast();
      busyToast = null;
    }
    var path = layer + "/" + name;
    api("/api/delete/prepare", { path: path }).then(function (prep) {
      var blockers = C.blockerItems(prep && ((prep.preview && prep.preview.blockers) || prep.blockers));
      if (blockers.length || !prep.token) {
        if (!blockers.length) blockers = [{ code: "delete_blocked", text: "服务器没有给出删除令牌，请稍后再试" }];
        showBlocked(name, blockers, btn);
        return null;
      }
      var pv = prep.preview || prep;
      var count = pv.file_count || prep.file_count || 0;
      var keep = pv.trash_retention_days ? "回收区保留 " + pv.trash_retention_days + " 天，期间可以恢复。" : "删除后保留一段时间，期间可以恢复。";
      var cons = ["里面共有 " + count + " 个文件，一并移入回收区。", keep].concat(pv.reseal_note ? [pv.reseal_note] : []).concat(pv.remote_note ? [pv.remote_note] : []);
      var confirmTarget = prep.name || name;
      return C.confirm({
        title: "删除版本文件夹「" + name + "」？",
          cons: cons,
        bodyHtml:
          '<div class="lf">' +
          '<label for="vr-delete-reason">删除原因（必填）</label>' +
          '<span class="field"><textarea id="vr-delete-reason" class="sans" rows="2" placeholder="请填写删除原因（将写入审计日志）"></textarea></span>' +
          "</div>",
        confirmText: "删除本版本",
        danger: true,
        requireText: confirmTarget,
        returnFocus: btn,
        onOpen: function (modal, okBtn) {
          var typeInput = modal.querySelector("#vr-confirm-type");
          var reasonInput = modal.querySelector("#vr-delete-reason");
          function syncOk() {
            var textOk = !typeInput || typeInput.value === confirmTarget;
            var reasonOk = reasonInput && reasonInput.value.trim().length > 0;
            okBtn.disabled = !(textOk && reasonOk);
          }
          if (typeInput) typeInput.addEventListener("input", syncOk);
          if (reasonInput) reasonInput.addEventListener("input", syncOk);
          syncOk();
        },
        onConfirm: function (modal) {
          var reasonInput = modal.querySelector("#vr-delete-reason");
          var reason = reasonInput ? reasonInput.value.trim() : "";
          if (!reason) return false;
          return { reason: reason };
        }
      }).then(function (res) {
        if (!res || !res.reason) return null;
        return api("/api/delete", { path: path, token: prep.token, confirm_name: confirmTarget, reason: res.reason });
      });
    }).then(function (resp) {
      if (!resp || !resp.task_id) return resp;
      // Redesign v2 D7: sealed layer — wait for 解封 → 回收区 → 重新封版.
      // Stays until the task ends (batch 4 review P2-3).
      busyToast = C.toast("正在删除并重新封版「" + name + "」…", { icon: "trash", tone: "idle", ms: 600000 });
      return C.waitSealTask(resp.task_id);
    }).then(function (resp) {
      endBusyToast();
      if (!resp) return;
      C.toast("已移入回收区：" + name + (J.me ? " · 由 " + J.me + " 删除" : ""), { icon: "trash", tone: "idle" });
      // Hero counts, the manifest view and the cards all change.
      setTimeout(function () { window.location.reload(); }, 600);
    }).catch(function (e) {
      endBusyToast();
      if (sessionExpired(e)) return;
      if (C.isDeleteRefusal(e) || code(e) === "sealed") {
        showBlocked(name, [{ code: code(e) === "sealed" ? "sealed" : "delete_blocked", text: e.message }], btn);
        return;
      }
      C.toast("删除失败：" + e.message, { error: true });
    });
  }

  // ---------- rc6 B2: 清理旧功能版 ----------
  // Only on a 功能版本 layer, only for logged-in users (版本管理员 and
  // 系统管理员). Removes the site copy only — JFrog is never touched.
  var cleanable = {};
  var cleanList = [];
  var fcleanSlot = null;
  function loadCleanable() {
    if (!isFeatureLayer() || !J.user) return;
    api("/api/feature-cleanup/preview", { layer: layer }).then(function (r) {
      cleanList = (r && r.cleanable) || [];
      cleanable = {};
      cleanList.forEach(function (c) { cleanable[c.name] = c; });
      if (lastLatest) renderLatest(lastLatest);
      renderCleanAll();
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      C.toast("读取可清理的旧功能版失败：" + e.message, { error: true });
    });
  }
  function renderCleanAll() {
    if (!copySlot) return;
    if (!fcleanSlot) {
      fcleanSlot = document.createElement("span");
      fcleanSlot.id = "fclean-slot";
      copySlot.parentNode.insertBefore(fcleanSlot, copySlot.nextSibling);
    }
    fcleanSlot.innerHTML = cleanList.length
      ? '<button type="button" class="btn btn-sm" id="btn-fclean-all" data-tip="每个子版本只保留最新的功能版，其余 ' + cleanList.length + ' 个移入回收区（保留 7 天），JFrog 上的文件保留">' + ICON.trash + "清理 " + cleanList.length + " 个旧版</button>"
      : "";
  }
  function batchName() {
    var segs = String(layer).split("/");
    return segs.length >= 2 ? segs[1] : "";
  }
  function cleanFeatures(btn, names, all) {
    if (running) { C.toast(BUSY_TIP, { error: true }); return; }
    var items = names.map(function (n) { return cleanable[n]; }).filter(Boolean);
    if (!items.length) { C.toast("没有可清理的旧功能版", { error: true }); return; }
    var target = all ? batchName() : names[0];
    var total = items.reduce(function (a, c) { return a + (c.size || 0); }, 0);
    var cons = ["7 天内系统管理员可以恢复。", "只删本站，JFrog 上的文件保留。"];
    if (isSealed()) cons.push("本层已封版：会先解封、移走再重新封版，其余版本内容不变。");
    else if (ls && ls.unseal_mode) cons.push("解封窗口保持不变，其他旧版本继续锁定。");
    var reasonDefault = "已被新功能版替代";
    C.confirm({
      title: all ? "只保留最新功能版？" : "清理旧功能版「" + names[0] + "」？",
      sum: { num: items.length, text: "个旧版移入回收区", note: "腾出 " + C.fmtSize(total) + (all ? "，每个子版本的最新版保留" : "，已有更新的 " + items[0].newer_by) },
      more: all ? { label: "看是哪 " + items.length + " 个", items: items.map(function (c) { return [c.name, C.fmtSize(c.size || 0)]; }) } : null,
      cons: cons,
      bodyHtml:
        '<div class="lf">' +
        '<label for="vr-fclean-reason">原因（必填）</label>' +
        '<span class="field"><textarea id="vr-fclean-reason" class="sans" rows="2">' + esc(reasonDefault) + "</textarea></span>" +
        "</div>",
      confirmText: all ? "清理 " + items.length + " 个" : "清理",
      danger: true,
      requireText: target,
      returnFocus: btn,
      onOpen: function (modal, okBtn) {
        var typeInput = modal.querySelector("#vr-confirm-type");
        var reasonInput = modal.querySelector("#vr-fclean-reason");
        function syncOk() {
          var textOk = !typeInput || typeInput.value === target;
          okBtn.disabled = !(textOk && reasonInput && reasonInput.value.trim());
        }
        if (typeInput) typeInput.addEventListener("input", syncOk);
        if (reasonInput) reasonInput.addEventListener("input", syncOk);
        syncOk();
      },
      onConfirm: function (modal) {
        var reasonInput = modal.querySelector("#vr-fclean-reason");
        var reason = reasonInput ? reasonInput.value.trim() : "";
        if (!reason) return false;
        return { reason: reason };
      }
    }).then(function (res) {
      if (!res || !res.reason) return null;
      var body = { layer: layer, reason: res.reason, confirm: target };
      if (all) body.all_older = true; else body.folders = names;
      return api("/api/feature-cleanup", body);
    }).then(function (resp) {
      if (!resp || !resp.task_id) return;
      C.toast("正在清理旧功能版…", { icon: "trash", tone: "idle" });
      pollCleanup(resp.task_id);
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      C.toast("清理失败：" + e.message, { error: true });
      loadCleanable();
    });
  }
  function pollCleanup(id, fails) {
    fails = fails || 0;
    api("/api/seal/status", { task_id: id }).then(function (t) {
      if (t.state === "running") { setTimeout(function () { pollCleanup(id, 0); }, 800); return; }
      var n = (t.cleaned || []).length;
      if (t.state === "done") {
        C.toast("已清理 " + n + " 个旧功能版，移入回收区（保留 7 天）", { icon: "trash", tone: "idle" });
      } else {
        C.toast("清理未全部完成（已清理 " + n + " 个）：" + (t.error || "未知原因"), { error: true });
      }
      setTimeout(function () { window.location.reload(); }, 800);
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      if (fails + 1 >= 5) {
        C.toast("读取清理进度失败：" + e.message + "。请刷新页面查看结果（清理在服务器上继续进行）", { error: true });
        return;
      }
      setTimeout(function () { pollCleanup(id, fails + 1); }, 2000);
    });
  }
  document.addEventListener("click", function (e) {
    var t = e.target.closest ? e.target : null;
    if (!t) return;
    var one = t.closest("[data-fclean]");
    if (one && gridEl.contains(one)) { cleanFeatures(one, [one.getAttribute("data-fclean")], false); return; }
    var all = t.closest("#btn-fclean-all");
    if (all) cleanFeatures(all, cleanList.map(function (c) { return c.name; }), true);
  });

  // ---------- loading ----------
  function loadLayerStatus() {
    return api("/api/seal/layer-status", { path: layer }).then(function (r) {
      ls = r;
      C.layerStatus = r;
      lsSig = JSON.stringify(r);
      renderHero();
      try { document.dispatchEvent(new CustomEvent("vr:layer-status", { detail: r })); } catch (e) {}
      return r;
    }).catch(function (e) {
      if (sessionExpired(e)) return null;
      say("读取封版状态失败：" + e.message, true);
      return null;
    });
  }
  // The last answers drawn (JSON text): the quiet foreground
  // refresh below only draws again when an answer differs.
  var latestSig = "";
  var lsSig = "";
  function loadLatest() {
    return api("/api/jfrog/latest", { path: layer }).then(function (l) {
      latestSig = JSON.stringify(l);
      return renderLatest(l);
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      say(e.message, true);
      if (!lastLatest) stripUnread();
    });
  }
  function stripUnread() {
    var strip = document.getElementById("pub-strip"), p = document.getElementById("strip-sub");
    if (strip) strip.setAttribute("data-phase", "unread");
    if (p) p.textContent = "没读到上传状态，请刷新页面重试。";
  }
  // 0.8.6 B5: re-read everything the page shows from the server —
  // the layer state and hero numbers, then the cards, capsules and
  // step bar drawn from them. Used when a task ends, after a
  // verify, and (as C.refreshLayerPage) by upload.js after files
  // landed in this layer.
  function refreshLayerPage() {
    return Promise.all([loadLayerStatus(), api("/api/jfrog/latest", { path: layer })]).then(function (r) {
      latestSig = JSON.stringify(r[1]);
      if (r[0]) lsSig = JSON.stringify(r[0]);
      renderLatest(r[1]);
      if (renderedState && r[0] && r[0].state && r[0].state !== renderedState) staleReload();
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      say(e.message, true);
    });
  }
  C.refreshLayerPage = refreshLayerPage;
  // 0.8.6 B5 / E: until now this page learned about the world only
  // from its own actions — a task another admin started or
  // finished, a seal / unseal done in another window, stayed
  // invisible until F5. While the page is in the foreground and no
  // task of its own is being followed, both views are re-read
  // quietly every 20 s and drawn only when something changed. A
  // changed LAYER state also changes the server-rendered banner and
  // menu, which this script cannot redraw: reload once (at most
  // once a minute, like the version-folder page does).
  var IDLE_MS = 20000;
  var renderedState = "";
  // The whole-page reload goes through C.autoReload (app.js): while
  // the user is typing, has a dialog / sheet / drawer open or has
  // boxes ticked, it does not happen — the caller keeps its partial
  // re-read, the wish is remembered, and idleRefresh (the beat
  // below) carries it out once the page is quiet. True = a reload
  // is on its way; false = throttled or held back.
  function staleReload() {
    var key = "vr-layer-state-reload:" + layer;
    var last = 0;
    try { last = Number(sessionStorage.getItem(key)) || 0; } catch (e) {}
    if (Date.now() - last < 60000) return false;
    return C.autoReload("layer-state", function () {
      try { sessionStorage.setItem(key, String(Date.now())); } catch (e) {}
      C.toast("本层的封版状态已变化，正在刷新本页");
    }, 900);
  }
  function followingTask() { return Object.keys(polling).length > 0; }
  // Un-ticks the user made on pickable cards live in cardSel, which
  // outlives a card re-render (the DOM default does not): a reload
  // would bring the boxes back ticked.
  C.addBusyProbe(function () {
    var rows = liveRows(lastLatest);
    for (var i = 0; i < rows.length; i++) {
      if (!pickState(rows[i]).dis && cardSel[rows[i].name] === false) return "勾选";
    }
    return "";
  });
  function idleRefresh() {
    if (document.hidden || followingTask() || auto.busy || sheetMode === "plan") return;
    // The beat: a reload held back earlier goes ahead once the page is quiet.
    if (C.hasPendingReload() && C.flushPendingReload()) return;
    Promise.all([api("/api/seal/layer-status", { path: layer }), api("/api/jfrog/latest", { path: layer })]).then(function (r) {
      clearOfflineNote(); // the server answered again: the notice is obsolete
      if (followingTask()) return; // a task of ours started meanwhile
      var st = r[0], latest = r[1];
      // Reload going ahead: nothing else to do. Held back (busy or
      // throttled): fall through to the partial re-read below.
      if (renderedState && st.state && st.state !== renderedState && staleReload()) return;
      var a = JSON.stringify(st), b = JSON.stringify(latest);
      if (a === lsSig && b === latestSig) return;
      lsSig = a;
      latestSig = b;
      ls = st;
      C.layerStatus = st;
      renderHero();
      renderLatest(latest);
    }).catch(function (e) { sessionExpired(e); });
  }
  setInterval(idleRefresh, IDLE_MS);
  document.addEventListener("visibilitychange", function () { if (!document.hidden) idleRefresh(); });

  // ---------- sheet ----------
  var sheetReturnFocus = null;
  function openSheet(mode) {
    if (!sheet) return;
    sheetMode = mode;
    if (!sheet.classList.contains("is-open")) {
      sheetReturnFocus = document.activeElement;
      sheet.classList.add("is-open");
      if (scrim) scrim.classList.add("is-open");
      sheet.setAttribute("aria-hidden", "false");
      setTimeout(function () { if (shTitle) shTitle.focus(); }, 30);
    }
  }
  function closeSheet() {
    if (!sheet || !sheet.classList.contains("is-open")) return;
    sheet.classList.remove("is-open");
    if (scrim) scrim.classList.remove("is-open");
    sheet.setAttribute("aria-hidden", "true");
    sheetMode = "";
    if (sheetReturnFocus && sheetReturnFocus.focus) sheetReturnFocus.focus();
  }
  if (scrim) scrim.addEventListener("click", closeSheet);
  var shX = document.getElementById("jsh-x");
  if (shX) shX.addEventListener("click", closeSheet);
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape" && sheet && sheet.classList.contains("is-open") && !document.querySelector(".modal")) closeSheet();
  });
  if (shFoot) shFoot.addEventListener("click", function (e) {
    if (e.target.closest && e.target.closest("[data-close-sheet]")) closeSheet();
  });
  function setSub(extra) {
    if (!shSub) return;
    shSub.innerHTML = esc(layer.split("/").join(" / ")) + (lastPlan ? ' → <span class="mono">' + esc(lastPlan.base_prefix || "") + "</span>" : "") +
      (extra || "") + " · 本站不会删除或覆盖 JFrog 上已有的文件";
  }

  // 0.8.6 B1: while a layer's first-time preparation (back-filling
  // check values) runs, the plan answers at once with `prep` and
  // every folder reads precheck 「preparing」. The sheet then shows
  // the preparation progress in its own progress area and asks the
  // plan again until prep is gone; only then are the real
  // verdicts drawn. Asking stops when the sheet is closed, turns
  // into the task view, or a newer plan request started.
  var PLAN_POLL_MS = 2000;
  var planSeq = 0;
  function prepActive(plan) {
    if (!plan) return false;
    if (plan.prep && plan.prep.active !== false) return true;
    return (plan.folders || []).some(function (f) { return f.precheck === "preparing"; });
  }
  function prepBlockHTML(prep) {
    var f = C.prepFrac(prep);
    return '<div class="task-total" id="jsh-prep" role="status"><div class="prog' + (f === null ? " is-indeterminate" : "") +
      '" style="--v:' + (f || 0).toFixed(4) + '"><i></i></div>' +
      '<span class="num muted" data-prep-text>' + esc(C.prepText(prep)) + "</span></div>";
  }
  // Poll answer while still preparing: move the bar, the numbers
  // and the per-folder notes in place (no re-render, so a focused
  // 「关闭」 button keeps focus).
  function updatePlanPrep(plan) {
    var box = document.getElementById("jsh-prep");
    if (box) {
      var f = C.prepFrac(plan.prep);
      var bar = box.querySelector(".prog");
      bar.classList.toggle("is-indeterminate", f === null);
      bar.style.setProperty("--v", (f || 0).toFixed(4));
      box.querySelector("[data-prep-text]").textContent = C.prepText(plan.prep);
    }
    var notes = {};
    (plan.folders || []).forEach(function (fl) {
      if (fl.precheck === "preparing") notes[fl.name] = fl.precheck_note || PRECHECK_TEXT.preparing;
    });
    shBody.querySelectorAll("[data-why-for]").forEach(function (el) {
      var n = notes[el.getAttribute("data-why-for")];
      if (n !== undefined && el.textContent !== n) el.textContent = n;
    });
    var ft = shFoot.querySelector("[data-prep-foot]");
    if (ft) ft.textContent = C.prepText(plan.prep);
  }
  function fetchPlan() {
    var mine = ++planSeq;
    var preparing = false;
    var fails = 0;
    openSheet("plan");
    if (shCap) shCap.innerHTML = "";
    shTitle.textContent = "上传到 JFrog";
    shBody.innerHTML = '<div class="pre late"><span class="spin-dot"></span>正在读取计划与远端预检…<div class="skel" style="width:160px"></div></div>';
    shFoot.innerHTML = '<div class="sum grow"><b>正在预检远端…</b></div><button type="button" class="btn" data-close-sheet>取消</button>';
    setSub("");
    say("正在读取计划与远端预检…");
    function ask() {
      return api("/api/jfrog/plan", { path: layer }).then(function (plan) {
        if (mine !== planSeq || sheetMode !== "plan") return;
        fails = 0;
        lastPlan = plan;
        say("");
        if (prepActive(plan)) {
          preparing = true;
          if (document.getElementById("jsh-prep")) updatePlanPrep(plan); else renderPlan(plan);
          setTimeout(ask, PLAN_POLL_MS);
          return;
        }
        renderPlan(plan);
        recordBlocked(plan);
      }).catch(function (e) {
        if (mine !== planSeq || sheetMode !== "plan") return;
        if (sessionExpired(e)) return;
        // One lost answer must not end the wait for the preparation.
        if (preparing && ++fails < 4) { setTimeout(ask, PLAN_POLL_MS * 2); return; }
        say("读取计划失败：" + e.message, true);
        shBody.innerHTML = '<p class="msg err">读取计划失败：' + esc(e.message) + "</p>";
        shFoot.innerHTML = '<span class="grow"></span><button type="button" class="btn" data-close-sheet>关闭</button>';
      });
    }
    return ask();
  }

  // The plan's verdicts live only in the sheet. A folder found
  // blocked there whose card does not say so yet is rechecked (read
  // only on JFrog, recorded here), so that its card carries the
  // details and the path to clean after the sheet is closed.
  function recordBlocked(plan) {
    var rows = {};
    liveRows(lastLatest).forEach(function (fs) { rows[fs.name] = fs; });
    var names = (plan.folders || []).filter(function (f) {
      var fs = rows[f.name];
      return f.precheck === "blocked" && fs && statusKey(fs) !== "blocked" && !fs.blocked;
    }).map(function (f) { return f.name; });
    if (!names.length) return;
    names.reduce(function (chain, name) {
      return chain.then(function () { return recheckOne(name).catch(function () {}); });
    }, Promise.resolve()).then(function () { return loadLatest(); });
  }

  function planRowState(f) {
    // preset: only folders the precheck clears for transfer
    // 0.8.6 B1: still preparing — no verdict yet, nothing to tick;
    // the server's note (with x/y) is shown as it is.
    if (f.precheck === "preparing") return { dis: true, checked: false, why: f.precheck_note || PRECHECK_TEXT.preparing };
    if (!f.valid) return { dis: true, checked: false, why: f.invalid_reason || "不可上传" };
    if (f.precheck === "consistent") return { dis: true, checked: false, why: PRECHECK_TEXT.consistent };
    if (f.precheck === "blocked") return { dis: true, checked: false, why: PRECHECK_TEXT.blocked };
    if (f.precheck === "undetermined") return { dis: true, checked: false, why: PRECHECK_TEXT.undetermined + (f.precheck_note ? "：" + f.precheck_note : "") + "；可点「重新预检」" };
    // #3: the card selection presets the plan — a folder the user
    // unticked on its card stays unticked here; everything else
    // follows the precheck preset.
    var preset = f.precheck === "empty" || f.precheck === "resume";
    return { dis: false, checked: preset && cardSel[f.name] !== false, why: "" };
  }
  function renderPlan(plan) {
    setSub("");
    var prepping = prepActive(plan);
    var html = "";
    // 0.8.6 B1: the preparation progress heads the sheet, in the
    // same progress block the task view uses.
    if (prepping) html += prepBlockHTML(plan.prep);
    // 0.8.6 B3: the seal result's heads-up (first upload of this
    // layer computes missing check values first and is slow) —
    // kept in front of the sheet where the wait will be felt.
    if (C.sidecarWarning) html += C.warmBarHTML(C.sidecarWarning);
    if (plan.root_file_count > 0 && plan.root_message) html += '<p class="msg warn">' + ICON.warn + "<span>" + esc(plan.root_message) + "</span></p>";
    (plan.messages || []).forEach(function (m) { html += '<p class="msg info">' + ICON.info + "<span>" + esc(m) + "</span></p>"; });
    var nb = (plan.folders || []).filter(function (f) { return f.precheck === "blocked"; }).length;
    // components.md §7: with ≥2 folders blocked the panel top
    // carries the group strip and the same copy action.
    if (nb >= 2) {
      html += '<div class="group-strip">' + ICON.noEntry + '<span class="grow"><strong>' + nb +
        " 个版本文件夹需先清理远端</strong>，可以把路径一次发给 JFrog 管理员。</span>" +
        '<button type="button" class="btn btn-sm" id="btn-copy-admin-sheet">' + ICON.copy + "复制给 JFrog 管理员</button></div>";
    }
    var anyUndetermined = false;
    (plan.folders || []).forEach(function (f) {
      var s = planRowState(f);
      if (f.precheck === "undetermined") anyUndetermined = true;
      var tone = f.precheck === "preparing" ? "progress" : f.precheck === "blocked" ? "danger" : f.precheck === "consistent" ? "uploaded" : f.precheck === "undetermined" ? "pending" : f.valid ? "idle" : "danger";
      html += '<div class="prow' + (f.precheck === "blocked" ? " is-blocked" : "") + '"><header>' +
        '<label class="check" data-tip="' + esc(s.why ? "不能勾选：" + s.why : "") + '"><input type="checkbox" class="jfrog-folder" value="' + esc(f.name) + '"' +
        (s.dis ? " disabled" : "") + (s.checked ? " checked" : "") + ' aria-label="选择 ' + esc(f.name) + '">' +
        '<svg class="ck" viewBox="0 0 22 22"><rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6"/><path class="ck-mark" d="M6 11.5l3.5 3.5L16 8"/></svg></label>' +
        '<span class="tile tile-sm" data-ft="folder">' + ICON.folder + "</span>" +
        '<div class="grow"><h3>' + esc(f.name) + '</h3><div class="facts"><span>' + f.file_count + " 个文件 · " + esc(C.fmtSize(f.total_bytes)) + "</span>" +
        '<span>目标 <span class="mono">' + esc(f.target_prefix) + "</span></span></div></div>" +
        (f.precheck ? cap(tone, PRECHECK_TEXT[f.precheck] ? (f.precheck === "preparing" ? "准备中" : f.precheck === "blocked" ? "需先清理远端" : f.precheck === "consistent" ? "已上传" : f.precheck === "undetermined" ? "无法判定" : f.precheck === "resume" ? "可续传" : "可上传") : f.precheck, PRECHECK_CAP[f.precheck] || {}) : "") +
        "</header>" +
        (s.why ? '<p class="why-off">' + ICON.info + '<span data-why-for="' + esc(f.name) + '">' + esc(s.why) + "</span></p>" : "") +
        (!s.why && f.precheck ? '<p class="why-off">' + ICON.check + "<span>" + esc(PRECHECK_TEXT[f.precheck] || f.precheck) + (f.precheck_note ? "（" + esc(f.precheck_note) + "）" : "") + "</span></p>" : "") +
        (f.warn ? '<p class="msg warn">' + esc(f.warn) + "</p>" : "") +
        (f.collision_note ? '<p class="msg warn">' + esc(f.collision_note) + "</p>" : "") +
        "</div>";
    });
    (plan.empty_folders || []).forEach(function (n) {
      html += '<p class="msg info">' + ICON.info + "<span>" + esc(n) + " — 空文件夹，不上传</span></p>";
    });
    if (!(plan.folders || []).length) html += '<p class="msg info">' + ICON.info + "<span>封版清单里没有可上传的版本文件夹。</span></p>";
    shBody.innerHTML = html;
    function foot() {
      if (prepping) {
        shFoot.innerHTML = '<div class="sum grow"><b data-prep-foot>' + esc(C.prepText(plan.prep)) + "</b>" +
          '<span class="muted">完成后自动继续预检，不用重复点击。</span></div>' +
          '<button type="button" class="btn" data-close-sheet>关闭</button>';
        return;
      }
      var sel = selected(plan);
      var files = 0, bytes = 0;
      sel.forEach(function (f) { files += f.file_count || 0; bytes += f.total_bytes || 0; });
      shFoot.innerHTML = '<div class="sum grow"><b>' + (sel.length
        ? "将上传 " + sel.length + " 个版本文件夹 · " + files + " 个文件 · " + esc(C.fmtSize(bytes)) + " 到 " + esc(plan.base_prefix || "")
        : "没有勾选可上传的版本文件夹") + "</b>" +
        (nb ? '<span class="warn">' + ICON.warn + nb + " 个需先清理远端，不在本次上传内</span>" : '<span class="muted">勾选已按远端检查结果预设</span>') + "</div>" +
        (anyUndetermined ? '<button type="button" class="btn" id="btn-jfrog-replan">' + ICON.refresh + "重新预检</button>" : "") +
        '<button type="button" class="btn" data-close-sheet>取消</button>' +
        '<button type="button" class="btn btn-primary" id="btn-jfrog-go"' + (sel.length ? "" : ' aria-disabled="true" data-tip="至少勾选一个可上传的版本文件夹"') + ">" + ICON.up + "确认上传</button>";
      var go = document.getElementById("btn-jfrog-go");
      go.addEventListener("click", function () {
        var names = selected(plan).map(function (f) { return f.name; });
        if (!names.length) { say("请至少勾选一个版本文件夹", true); return; }
        go.setAttribute("aria-busy", "true");
        startUpload(names, plan.plan_digest, { fromSheet: true });
      });
      var rp = document.getElementById("btn-jfrog-replan");
      if (rp) rp.addEventListener("click", fetchPlan);
    }
    shBody.querySelectorAll(".jfrog-folder").forEach(function (cb) {
      cb.addEventListener("change", function () {
        // A choice made in the panel carries back to the card.
        cardSel[cb.value] = cb.checked;
        foot();
      });
    });
    foot();
  }
  function selected(plan) {
    var names = {};
    shBody.querySelectorAll(".jfrog-folder:checked").forEach(function (cb) { names[cb.value] = 1; });
    return (plan.folders || []).filter(function (f) { return names[f.name]; });
  }

  function uploadErrorText(e) {
    var c = code(e);
    if (c === "target_locked") return "目标路径已被其他上传任务占用：" + e.message;
    if (c === "jfrog_not_ready") return "JFrog 一键上传未就绪：" + e.message;
    if (c === "not_sealed" || c === "seal_abnormal" || c === "manifest_tampered") return e.message + "（请刷新页面查看封版状态）";
    return e.message;
  }
  function startUpload(folders, digest, opts) {
    opts = opts || {};
    say("正在发起上传…");
    return api("/api/jfrog/upload", { path: layer, folders: folders, plan_digest: digest || "" }).then(function (task) {
      say(task.existing ? "该层已有任务在进行，继续跟踪" : "任务已发起");
      C.sidecarWarning = ""; // the upload this heads-up was about has begun
      if (!task.state) task.state = "running"; // first status tick fills the rest
      lastTask = task;
      running = true;
      document.body.setAttribute("data-jfrog-running", "1");
      openSheet("task");
      renderTask(task);
      pollTask(task.task_id);
      loadLatest();
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      var c = code(e);
      if (c === "plan_expired" && opts.fromSheet) {
        say("计划已过期（模板、清单或分组已变化），已重新读取，请再确认一次", true);
        fetchPlan();
        return;
      }
      if (c === "plan_expired" && opts.light && !opts.retried) {
        return startLight(folders[0], null, true);
      }
      // §0.5 item 6: a folder that became History (or left the
      // manifest) between render and click is refused with
      // folder_not_in_manifest — not an error to show: refresh the
      // cards (it moves to the History fold) and say so plainly.
      if (c === "folder_not_in_manifest") {
        var go0 = document.getElementById("btn-jfrog-go");
        if (go0) go0.removeAttribute("aria-busy");
        say("「" + folders.join("、") + "」已不在当前封版清单中，页面已刷新");
        loadLatest();
        return;
      }
      var go = document.getElementById("btn-jfrog-go");
      if (go) go.removeAttribute("aria-busy");
      say("发起失败：" + uploadErrorText(e), true);
      loadLatest();
    });
  }
  // Card buttons: light plan → digest → upload (H3).
  function startLight(name, btn, retried) {
    if (running) { C.toast(BUSY_TIP, { error: true }); return Promise.resolve(); }
    if (btn) btn.setAttribute("aria-busy", "true");
    say("正在发起「" + name + "」的上传…");
    return api("/api/jfrog/plan", { path: layer, light: true }).then(function (plan) {
      return startUpload([name], plan.plan_digest, { light: true, retried: !!retried });
    }).catch(function (e) {
      if (sessionExpired(e)) return;
      say("发起失败：" + uploadErrorText(e), true);
    }).finally(function () { if (btn) btn.removeAttribute("aria-busy"); });
  }

  // ---------- task (sheet) ----------
  function canStop(task) {
    return !!J.admin || (!!J.user && task.user === J.user);
  }
  // What has been sent so far, of a task or of one version folder:
  // settled files plus the server's running estimate. While files are
  // still moving it stays below 100%.
  function liveProgress(x) {
    var folders = x.folders || [x];
    var p = { bytes: x.done_bytes || 0, total: x.total_bytes || 0, frac: null, done: 0, count: 0 };
    folders.forEach(function (fr) {
      p.bytes += fr.live_bytes || 0;
      p.done += (fr.uploaded_count || 0) + (fr.skipped_count || 0) + (fr.batch_done || 0);
      p.count += fr.file_count || 0;
    });
    p.bytes = Math.min(p.bytes, p.total);
    p.done = Math.min(p.done, p.count);
    if (p.total > 0) p.frac = p.bytes / p.total;
    else if (p.count > 0) p.frac = p.done / p.count;
    if (p.frac !== null && folders.some(function (fr) { return flyingOf(fr).length; })) p.frac = Math.min(p.frac, 0.99);
    return p;
  }
  // The files one folder is sending right now, biggest first. Files sent
  // one by one come from the current_file fields.
  function flyingOf(fr) {
    if (fr.outcome || fr.phase !== PHASE_UPLOADING) return [];
    if (fr.in_flight && fr.in_flight.length) return fr.in_flight;
    if (!fr.current_file || fr.batch_total) return [];
    return [{ rel: fr.current_file, size: fr.current_file_size, retries: Math.max((fr.current_file_attempt || 1) - 1, 0),
      clock: C.elapsedHTML(fr.current_file_started_at, fr.current_file_elapsed_ms) }];
  }
  //   正在传 app.zip（120 MB / 258 MB）· 已用 2:05 · 重传 1 次
  // name: the version folder, given where files of several are listed.
  function flyingHTML(f, name) {
    var size = f.size > 0 ? "（" + (f.sent >= f.size - 1 ? "已发完，等 JFrog 确认，" : f.sent > 0 ? esc(C.fmtSize(f.sent)) + " / " : "") + esc(C.fmtSize(f.size)) + "）" : "";
    return "正在传 " + (name ? esc(name) + " 的 " : "") + '<span class="mono">' + esc(f.rel) + "</span>" + size +
      " · 已用 " + (f.clock || C.elapsedHTML(f.started_at, f.elapsed_ms)) +
      (f.retries > 0 ? ' · <span class="warn-t">重传 ' + f.retries + " 次</span>" : "");
  }
  // The lines under the total bar: how many files are done, and each
  // file being sent. Remaining time / ETA is omitted by design.
  function liveLineHTML(task) {
    if (task.state !== "running" || task.phase === "preparing") return "";
    var flying = [], count = 0, many = (task.folders || []).length > 1;
    (task.folders || []).forEach(function (fr) {
      flyingOf(fr).forEach(function (f) { flying.push({ f: f, name: many ? fr.name : "" }); });
      count += fr.file_count || 0;
    });
    if (!flying.length) return "";
    flying.sort(function (a, b) { return (b.f.size || 0) - (a.f.size || 0); });
    return '<div id="jsh-live"><p class="facts">已传完 ' + liveProgress(task).done + " / " + count + " 个文件，正在同时传 " + flying.length + " 个</p>" +
      flying.map(function (x) { return '<p class="facts">' + flyingHTML(x.f, x.name) + "</p>"; }).join("") + "</div>";
  }
  // 0.8.6 B4: per-folder stage durations, folded (closed) by
  // default. Unset times (zero time / empty) show nothing: a span
  // without a start is skipped; one without an end shows only the
  // stage name — or, while the folder is still in it, a live clock.
  function spansHTML(fr, task) {
    var rows = [];
    (fr.phase_spans || []).forEach(function (sp) {
      if (!sp || !sp.phase || C.isZeroTime(sp.started_at)) return;
      var s = C.timeMs(sp.started_at), e = C.timeMs(sp.finished_at);
      var d = "";
      if (!isNaN(s) && !isNaN(e) && e >= s) d = esc(C.fmtDuration(e - s));
      else if (isNaN(e) && task.state === "running" && !fr.outcome) d = "进行中 · 已用 " + C.elapsedHTML(sp.started_at, sp.elapsed_ms);
      rows.push("<li><span>" + esc(sp.phase) + "</span>" + (d ? '<span class="muted">' + d + "</span>" : "") + "</li>");
    });
    if (!rows.length) return "";
    return '<details class="detail" data-spans><summary>' + ICON.chev + "阶段耗时" +
      '<span class="muted" style="margin-left:auto">展开查看</span></summary>' +
      '<div class="grp"><ul>' + rows.join("") + "</ul></div></details>";
  }
  // ---------- rc6 B3: measured speed + read-only self-diagnosis ----------
  function fmtRate(bytes, ms) {
    if (!(bytes > 0) || !(ms > 0)) return "";
    return (bytes / 1048576 / (ms / 1000)).toFixed(1) + " MB/s";
  }
  // Per-file time and MB/s of one folder (files deployed by checksum
  // say 秒传; files of a CLI batch share one window, so the folder
  // rate is shown instead of a per-file one).
  function speedFoldHTML(fr, task) {
    var files = (task.files || []).filter(function (f) {
      return f.sub === fr.name && f.state === "uploaded" && f.duration_ms > 0;
    });
    if (!files.length) return "";
    files.sort(function (a, b) { return (b.size || 0) - (a.size || 0); });
    var batch = files.some(function (f) { return f.batch_window; });
    var rows = files.slice(0, 50).map(function (f) {
      var name = String(f.rel || "").slice(fr.name.length + 1);
      var rate = f.checksum_hit ? "秒传" : (f.batch_window ? "" : fmtRate(f.size, f.duration_ms));
      if (!f.checksum_hit && f.maybe_checksum_hit) rate = (rate ? rate + " · " : "") + "可能秒传";
      return "<li><span>" + esc(name) + '</span><span class="muted num">' + esc(C.fmtSize(f.size || 0)) +
        (f.batch_window ? "" : " · " + esc(C.fmtDuration(f.duration_ms))) + (rate ? " · " + esc(rate) : "") +
        (f.retries > 0 ? ' · <span class="warn-t"' + (f.retry_cause ? ' data-tip="' + esc(f.retry_cause) + '"' : "") + ">重传 " + f.retries + " 次</span>" : "") + "</span></li>";
    });
    var head = "";
    if (batch) {
      // Same rule as the server's computeSpeed: valid windows only,
      // overlapping windows merged (a gap between the CLI batch and
      // a per-file retry is not transfer time).
      var bytes = 0, spans = [];
      files.forEach(function (f) {
        if (f.checksum_hit) return;
        var a = C.timeMs(f.started_at), b = C.timeMs(f.finished_at);
        if (isNaN(a) || isNaN(b) || b <= a) return;
        bytes += f.size || 0;
        spans.push([a, b]);
      });
      spans.sort(function (x, y) { return x[0] - y[0]; });
      var total = 0, cur = null;
      spans.forEach(function (sp) {
        if (cur && sp[0] <= cur[1]) { if (sp[1] > cur[1]) cur[1] = sp[1]; return; }
        if (cur) total += cur[1] - cur[0];
        cur = [sp[0], sp[1]];
      });
      if (cur) total += cur[1] - cur[0];
      var r = fmtRate(bytes, total);
      if (r) head = "<li><span>本文件夹（CLI 批量上传，按整批计）</span><span class=\"muted num\">" + esc(r) + "</span></li>";
    }
    return '<details class="detail" data-speed><summary>' + ICON.chev + "传输速度" +
      '<span class="muted" style="margin-left:auto">' + files.length + " 个文件</span></summary>" +
      '<div class="grp"><ul>' + head + rows.join("") + (files.length > 50 ? '<li class="muted">只列最大的 50 个</li>' : "") + "</ul></div></details>";
  }
  var DIAG_TONE = { network_limit: "sealed", proxy: "blocked", disk: "blocked", latency: "blocked", program: "blocked", retried: "blocked" };
  // What was really sent and what JFrog already had, said apart: only
  // the first has a speed.
  function sentParts(task) {
    var sp = task.speed, out = [];
    if (!sp) return out;
    if (sp.files > 0) {
      out.push("实际传输 " + sp.files + " 个文件，" + C.fmtSize(sp.bytes) + "，用时 " + C.fmtDuration(sp.transfer_ms) +
        "，" + Number(sp.mb_s || 0).toFixed(1) + " MB/s");
    }
    if (sp.checksum_hit_files) {
      out.push("秒传 " + sp.checksum_hit_files + " 个文件，" + C.fmtSize(sp.checksum_hit_bytes || 0) + "（JFrog 已有相同内容，没有传数据）");
    }
    return out;
  }
  function speedBlockHTML(task) {
    var sp = task.speed, dg = task.diag;
    if (!sp && !dg) return "";
    var h = '<div class="speed-sum" data-speed-sum>';
    var sent = sentParts(task);
    if (sent.length) {
      h += '<p class="facts"><b>' + sent.map(esc).join("；") + "</b></p>";
      if (sp.checksum_unknown) h += '<p class="facts"><span class="warn-t">可能含秒传</span>：没能查到 JFrog 已有哪些内容，速度可能偏高</p>';
    }
    var again = (task.files || []).filter(function (f) { return f.retries > 0; });
    if (again.length) {
      h += '<p class="facts"><span class="warn-t">' + again.length + " 个文件传输中断，从头重传共 " +
        again.reduce(function (n, f) { return n + f.retries; }, 0) + " 次</span>，这会拖慢上传</p>";
    }
    if (dg) {
      if (dg.state === "running") {
        h += '<p class="facts muted">正在做上传自诊断（只读下载、不写不删），约需几分钟…</p>';
      } else if (dg.conclusion) {
        h += '<p class="msg' + (dg.verdict === "network_limit" ? "" : " err") + '" data-tone="' + (DIAG_TONE[dg.verdict] || "idle") + '">上传自诊断：' + esc(dg.conclusion) + "</p>";
      }
    }
    return h + "</div>";
  }
  // Keep asking while the diagnosis runs after the task ended.
  var diagPolling = {};
  function pollDiag(id, n, fails) {
    if (diagPolling[id] && !n) return;
    diagPolling[id] = true;
    n = n || 0;
    fails = fails || 0;
    if (n > 200) { delete diagPolling[id]; return; }
    setTimeout(function () {
      api("/api/jfrog/status", { task_id: id }).then(function (task) {
        lastTask = task;
        if (sheetMode === "task") renderTask(task);
        if (task.diag && task.diag.state === "running") pollDiag(id, n + 1, 0);
        else delete diagPolling[id];
      }).catch(function (e) {
        if (sessionExpired(e) || fails + 1 >= 4) { delete diagPolling[id]; return; }
        pollDiag(id, n + 1, fails + 1);
      });
    }, 5000);
  }
  // 传完提醒: the tab title and a toast, so people can do something
  // else meanwhile. The title mark goes when the tab is looked at.
  var baseTitle = document.title;
  function notifyDone(task) {
    var ok = task.state === "done";
    var mark = ok ? "✓ 上传完成 · " : "✗ 上传结束 · ";
    document.title = mark + baseTitle;
    C.toast((ok ? "JFrog 上传完成" : "JFrog 上传结束：" + (TASK_TEXT[task.state] || task.state)) +
      sentParts(task).map(function (s) { return " · " + s; }).join("") +
      (task.speed && task.speed.checksum_unknown ? "（可能含秒传）" : ""), { error: !ok, tone: ok ? "primary" : "idle", icon: ok ? "check-circle" : "warn", ms: 8000 });
    var clear = function () {
      if (document.visibilityState === "visible") {
        setTimeout(function () { document.title = baseTitle; }, 4000);
        document.removeEventListener("visibilitychange", clear);
      }
    };
    if (document.visibilityState === "visible") clear();
    else document.addEventListener("visibilitychange", clear);
  }
  // 走代理就提示 (rc6 B3): red line with the cmd command.
  function renderProxyNote(chk) {
    var el = document.getElementById("jfrog-proxy-note");
    if (!chk || !(chk.proxy || chk.proxy_hidden)) { if (el) el.hidden = true; return; }
    if (!el) {
      el = document.createElement("p");
      el.id = "jfrog-proxy-note";
      el.className = "msg err";
      resultEl.parentNode.insertBefore(el, resultEl);
    }
    el.innerHTML = chk.proxy
      ? "JFrog 地址走了代理（" + esc(chk.proxy) + "），上传会被拖慢，建议加入 NO_PROXY。用管理员身份打开 cmd 执行：" +
        '<code class="mono">' + esc(chk.no_proxy_cmd || "") + "</code>，然后重启中转站服务。"
      : "JFrog 地址走了代理，上传会被拖慢。请联系系统管理员在“JFrog 仓库路径”设置页查看处理办法。";
    el.hidden = false;
  }

  // The panel body is rebuilt on every poll; folds the user opened
  // are keyed by folder + position and opened again afterwards.
  function openFoldKeys(root) {
    var open = {};
    root.querySelectorAll(".prow[data-fname]").forEach(function (p) {
      Array.prototype.forEach.call(p.querySelectorAll("details"), function (d, i) {
        if (d.open) open[p.getAttribute("data-fname") + "#" + i] = 1;
      });
    });
    return open;
  }
  function restoreFolds(root, open) {
    root.querySelectorAll(".prow[data-fname]").forEach(function (p) {
      Array.prototype.forEach.call(p.querySelectorAll("details"), function (d, i) {
        if (open[p.getAttribute("data-fname") + "#" + i]) d.open = true;
      });
    });
  }
  function renderTask(task) {
    if (sheetMode !== "task") return;
    shTitle.textContent = "上传到 JFrog";
    if (shCap) shCap.innerHTML = cap(taskTone(task.state), TASK_TEXT[task.state] || task.state, {
      cls: "cap-lg",
      tip: TASK_TIP[task.state] || "",
      tipTitle: TASK_TEXT[task.state] || ""
    });
    setSub(task.user_name || task.user ? " · 由 " + C.who(task.user_name || task.user, task.user || "", "", "") + " 发起" : "");
    var folders = task.folders || [];
    var doneN = folders.filter(function (fr) { return !!fr.outcome; }).length;
    var hasBytes = typeof task.done_bytes === "number" && task.total_bytes;
    var lp = liveProgress(task);
    var frac = hasBytes ? lp.frac : (folders.length ? doneN / folders.length : 0);
    // 0.8.6 B1: while the task is still preparing (back-filling
    // check values) the one progress block shows the preparation
    // numbers. The files' SHA1 / MD5 are empty until it ends:
    // nothing is compared or listed as a mismatch meanwhile.
    var preparing = task.state === "running" && task.phase === "preparing";
    var pf = preparing ? C.prepFrac(task.prep) : null;
    var barFrac = preparing ? (pf || 0) : frac;
    var barIndet = preparing ? pf === null : (task.state === "running" && !hasBytes && !doneN);
    var barText = preparing ? esc(C.prepText(task.prep)) : (hasBytes
      ? esc(C.fmtSize(lp.bytes)) + " / " + esc(C.fmtSize(task.total_bytes)) + " · " + Math.floor(frac * 100) + "%"
      : doneN + " / " + folders.length + " 个版本文件夹" + (task.total_bytes ? " · 共 " + esc(C.fmtSize(task.total_bytes)) : ""));
    // The panel is re-rendered on every poll: keep the 「明细」 /
    // 「阶段耗时」 folds the user opened (0.8.6 E).
    var openFolds = openFoldKeys(shBody);
    var html = '<p class="msg err" id="jsh-session" hidden></p>' +
      (task.message ? '<p class="facts">' + esc(task.message) + "</p>" : "") +
      '<div class="task-total"><div class="prog' + (barIndet ? " is-indeterminate" : "") + '" style="--v:' + barFrac.toFixed(4) + '"><i></i></div>' +
      '<span class="num muted">' + barText + "</span></div>" +
      liveLineHTML(task);
    folders.forEach(function (fr) {
      var files = fr.file_count ? (typeof fr.uploaded_count === "number"
        ? liveProgress(fr).done + " / " + fr.file_count + " 个文件" : fr.file_count + " 个文件") : "";
      html += '<div class="prow" data-fname="' + esc(fr.name) + '"><div class="stage' + (fr.outcome ? " done" : fr.phase && fr.phase !== PHASE_WAITING ? "" : " wait") + '"><span class="k">' + esc(fr.name) + "</span>" +
        "<span>" + (fr.outcome
          ? esc(OUTCOME_TEXT[fr.outcome] || fr.outcome) + (fr.reason ? " — " + esc(fr.reason) : fr.message ? " — " + esc(fr.message) : "")
          : esc(fr.phase || "等待中")) +
        "</span><span>" + esc(files) + "</span></div>" +
        (!preparing && fr.mismatches && fr.mismatches.length ? mismatchGroups(fr.mismatches) : "") +
        spansHTML(fr, task) + speedFoldHTML(fr, task) + "</div>";
    });
    html += speedBlockHTML(task);
    // A page opened (or reloaded) while the diagnosis still runs
    // keeps following it.
    if (TERMINAL[task.state] && task.diag && task.diag.state === "running" && task.task_id) pollDiag(task.task_id);
    var prevSession = document.getElementById("jsh-session");
    var sessionText = prevSession && !prevSession.hidden ? prevSession.textContent : "";
    shBody.innerHTML = html;
    restoreFolds(shBody, openFolds);
    if (sessionText) { var s2 = document.getElementById("jsh-session"); s2.textContent = sessionText; s2.hidden = false; }
    wireMMCopy(shBody);
    var foot;
    if (task.state === "running") {
      var isStopping = stopping || !!task.stopping;
      foot = '<div class="sum grow"><b>' + (isStopping ? "正在停止…" : (preparing ? "准备中：补算比对数据，完成后自动继续" : "进行中：" + doneN + " / " + folders.length + " 个版本文件夹已出结果")) + '</b><span class="muted">' + (isStopping ? "正在安全停止当前任务，已传完的文件会保留。" : "关掉面板任务也会在后台继续，卡片会实时更新。") + '</span></div>' +
        (canStop(task)
          ? '<button type="button" class="btn" id="btn-jfrog-stop"' + (isStopping ? ' disabled aria-busy="true"' : "") + ">" + (isStopping ? '<span class="busy-ring"></span>正在停止…' : ICON.stop + "停止") + "</button>"
          : '<span class="muted t13">只有任务发起人（' + esc(task.user_name || task.user || "") + "）或系统管理员可以停止</span>") +
        '<button type="button" class="btn" data-close-sheet>关闭（后台继续）</button>';
    } else {
      foot = '<div class="sum grow"><b>' + esc(TASK_TEXT[task.state] || task.state) + "</b>" +
        (task.message ? '<span class="muted">' + esc(task.message) + "</span>" : "") + "</div>" +
        '<button type="button" class="btn" data-close-sheet>关闭</button>';
    }
    shFoot.innerHTML = foot;
    var stopBtn = document.getElementById("btn-jfrog-stop");
    if (stopBtn) stopBtn.addEventListener("click", function () { confirmStop(task); });
  }
  var stopping = false;
  function confirmStop(task) {
    if (stopping) return;
    C.confirm({
      title: "停止这个上传任务？",
      level: 1,
      lead: "当前文件传完后停下，已传的文件保留，之后可以继续上传。",
      confirmText: "停止任务",
      danger: true
    }).then(function (ok) {
      if (!ok) return;
      stopping = true;
      if (sheetMode === "task") renderTask(lastTask || task);
      api("/api/jfrog/stop", { task_id: task.task_id }).then(function () {
        say("正在停止…");
      }).catch(function (e) {
        stopping = false;
        if (sessionExpired(e)) return;
        say("停止失败：" + e.message, true);
        if (sheetMode === "task") renderTask(lastTask || task);
      });
    });
  }

  var polling = {};
  var finishedAt = {};
  // 0.8.6: the 「暂时连不上服务器」 line used to
  // stay forever, also after the server was back. It is written when
  // the task polling gives up; the next answer that arrives on one of
  // the existing beats (idleRefresh, or a task poll) takes it away
  // again. Only that exact text is cleared, never a newer message.
  var OFFLINE_TEXT = "暂时连不上服务器，页面不再自动更新。任务仍在服务器上运行，刷新页面可继续查看。";
  function clearOfflineNote() {
    if (resultEl.textContent === OFFLINE_TEXT) say("");
  }
  // rc5 §5.2: timers never depend on this computer's clock, but a
  // large difference is worth one line in the developer console for
  // field diagnosis (info, never a dialog; once per page).
  var skewNoted = false;
  function noteClockSkew(serverNow) {
    if (skewNoted || !serverNow) return;
    var d = Date.now() - C.timeMs(serverNow);
    if (isNaN(d) || Math.abs(d) <= 5000) return;
    skewNoted = true;
    if (window.console && console.info) console.info("[VersionRelay] 本机时钟与服务器相差约 " + Math.round(d / 1000) + " 秒（计时以服务器为准，不受影响）");
  }
  function pollTask(id) {
    if (!id || polling[id]) return;
    // The task view said 「over」 a moment ago while the cards' own
    // answer may still lag: do not start asking again at once, or
    // the two would chase each other without pause.
    if (finishedAt[id] && Date.now() - finishedAt[id] < 5000) return;
    polling[id] = true;
    var n = 0;
    var lost = 0;
    var tick = function () {
      api("/api/jfrog/status", { task_id: id }).then(function (task) {
        lost = 0;
        noteClockSkew(task.server_now);
        clearOfflineNote();
        lastTask = task;
        if (sheetMode === "task") renderTask(task);
        updateRunBlocks();
        if (lastLatest) renderStrip(lastLatest);
        if (TERMINAL[task.state]) {
          delete polling[id];
          stopping = false;
          running = false;
          say(task.state === "done" ? "" : (task.message || "任务结束：" + (TASK_TEXT[task.state] || task.state)),
            task.state === "failed");
          // 0.8.6 B5: the task is over — re-read the layer state and
          // the cards, so the page shows the result by itself. If
          // the cards' answer still shows this task as running (it
          // lags the task view), ask once more shortly.
          finishedAt[id] = Date.now();
          notifyDone(task);
          if (task.diag && task.diag.state === "running") pollDiag(id);
          refreshLayerPage().then(function () {
            if (running && lastLatest && lastLatest.task && lastLatest.task.task_id === id) setTimeout(refreshLayerPage, 3000);
          });
        } else {
          n++;
          if (n % 4 === 0) loadLatest(); // cards follow the task phases
          setTimeout(tick, 1500);
        }
      }).catch(function (e) {
        // 0.8.6 E: a single lost answer used to end the polling for
        // good — the cards froze on 「进行中」 and stayed locked until
        // F5. Retry a few times; only a dead session or a longer
        // outage stops it, and says so.
        if (e && e.status === 401) { delete polling[id]; sessionExpired(e); return; }
        if (++lost < 6) { setTimeout(tick, 3000); return; }
        delete polling[id];
        say(OFFLINE_TEXT, true);
      });
    };
    tick();
  }

  if (startBtn) {
    startBtn.addEventListener("click", function () {
      if (running && lastTask) { openSheet("task"); renderTask(lastTask); return; }
      if (startBtn.getAttribute("aria-disabled") === "true") {
        say(startBtn.getAttribute("data-tip") || "JFrog 一键上传未就绪", true);
        return;
      }
      startErr = "";
      if (lastLatest) renderStrip(lastLatest);
      fetchPlan();
    });
  }

  Promise.all([loadLayerStatus(), loadLatest()]).then(function () {
    // The state the server rendered this page for (see idleRefresh).
    renderedState = (ls && ls.state) || "";
    // re-render once both answers are in (cards need the manifest
    // file counts; steps need the layer state)
    if (lastLatest) renderLatest(lastLatest);
    // principle 3: after sealing, the page reloads with #upload
    // and the plan sheet opens by itself.
    if (window.location.hash === "#upload") {
      try { history.replaceState(null, "", window.location.pathname + window.location.search); } catch (e) {}
      if (isSealed() && !running && startBtn && startBtn.getAttribute("aria-disabled") !== "true") fetchPlan();
    }
  });
  loadDiffCards();
  loadCleanable();

  // ---------- N9-08 一键发布 + N9-09 清理单与自动复检 ----------
  (function initOneClickPublish() {
    if (!layer || !C.api) return;
    var host = document.getElementById("pub-strip");
    if (!host) return;

    var bar = document.createElement("section");
    bar.id = "vr-oneclick-bar";
    bar.className = "vr-oneclick-bar";
    bar.setAttribute("aria-live", "polite");
    bar.innerHTML =
      '<div class="vr-oneclick-head" id="vr-pub-head" hidden>' +
        '<span class="vr-pub-pill" id="vr-pub-pill" data-state="idle">待发布</span>' +
        '<span id="vr-pub-msg"></span>' +
      '</div>' +
      '<div id="vr-cleanup-box" class="vr-cleanup-box" hidden></div>';
    var stripMain = host.querySelector(".strip-main"), acts = host.querySelector(".strip-acts");
    var oneBtn = document.createElement("button");
    oneBtn.type = "button";
    oneBtn.className = "btn";
    oneBtn.hidden = true; // 由 renderStrip 按阶段显示
    oneBtn.id = "btn-oneclick-publish";
    oneBtn.textContent = "完成并发布";
    oneBtn.setAttribute("data-tip", "封版、预检、上传到 JFrog、核对，一次做完");
    acts.insertBefore(oneBtn, acts.firstChild);
    stripMain.parentNode.insertBefore(bar, stripMain.nextSibling);

    var btnPub = document.getElementById("btn-oneclick-publish");
    var cleanupBox = document.getElementById("vr-cleanup-box");
    var pollTimer = null;
    var shownSig = "";

    // 已封版时只推勾选的版本，一个没勾就不能点；没封版时封版后推本层能上传的全部。
    function whyNot() {
      if (running) return "本层有上传任务在进行，结束后可用";
      var st = layerState();
      if (st === "sealed" && !pickedNames().length) return "没有勾选要上传的版本";
      if (st === "sealing") return "正在封版，完成后可用";
      if (st === "abnormal") return "封版异常，校验通过后可用";
      if (st === "unsealed" && lastLatest) {
        if (!liveRows(lastLatest).length) return "本层还没有版本";
        if (!ls || !ls.folders) return "正在读取本层状态，请稍候";
        if (!unsealedNames().names.length) return "本层没有能上传的版本：文件夹是空的，或名字含 JFrog 不允许的字符";
      }
      return "";
    }
    C.syncOneClick = function () {
      var why = whyNot();
      if (why) btnPub.setAttribute("aria-disabled", "true"); else btnPub.removeAttribute("aria-disabled");
      btnPub.setAttribute("data-tip", why || "封版、预检、上传到 JFrog、核对，一次做完");
    };

    function renderPipeline(p) {
      if (!p) return;
      pipe = p;
      // The run moved on (sealed, upload started, over): the strip,
      // cards and buttons still show the state before it.
      var sig = [p.id, p.state, p.stage, p.jfrog_task_id].join("|");
      if (sig !== shownSig && (shownSig || p.state === "publishing")) refreshLayerPage();
      shownSig = sig;
      if (lastLatest) { renderPrimary(lastLatest); renderStrip(lastLatest); updateSteps(lastLatest); }
      if (p.cleanup && p.cleanup.copy_text) {
        var hint = (p.recheck && p.recheck.hint) ? p.recheck.hint : "";
        cleanupBox.hidden = false;
        cleanupBox.innerHTML =
          '<div class="vr-cleanup-head"><strong>远端清理单</strong>' +
            '<div class="row">' +
              '<button type="button" class="btn btn-sm" id="btn-copy-cleanup">一键复制清理单</button>' +
              (p.recheck && p.recheck.state === "active"
                ? '<button type="button" class="btn btn-sm" id="btn-recheck-now">立即复检</button>' : '') +
            '</div>' +
          '</div>' +
          (hint ? '<p class="muted t13">' + esc(hint) + '</p>' : '') +
          '<pre class="vr-cleanup-pre">' + esc(p.cleanup.copy_text) + '</pre>';
        var copyBtn = document.getElementById("btn-copy-cleanup");
        if (copyBtn) {
          copyBtn.addEventListener("click", function () {
            C.copyText(p.cleanup.copy_text, copyBtn);
          });
        }
        var rcBtn = document.getElementById("btn-recheck-now");
        if (rcBtn) {
          rcBtn.addEventListener("click", function () {
            C.api("/api/publish/recheck-now", { id: p.id }).then(function (d) {
              if (d && d.pipeline) renderPipeline(d.pipeline);
            }).catch(function () {});
          });
        }
      } else {
        cleanupBox.hidden = true;
      }
      if (p.state === "publishing" || (p.recheck && p.recheck.state === "active")) {
        if (!pollTimer) {
          pollTimer = setInterval(refreshStatus, 2500);
        }
      } else if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = null;
      }
    }

    function refreshStatus() {
      C.api("/api/publish/status", { path: layer }).then(function (d) {
        if (d && d.found && d.pipeline) renderPipeline(d.pipeline);
      }).catch(function () {});
    }

    btnPub.addEventListener("click", function () {
      var why = whyNot();
      if (why || !lastLatest) { say(why || "正在读取本层状态，请稍候", true); return; }
      var sealed = isSealed();
      var pick = sealed ? { names: pickedNames(), skipped: [] } : unsealedNames();
      var names = pick.names;
      C.confirm({
        title: "完成并发布？",
        lead: sealed ? "依次预检、上传到 JFrog、核对，中途不用再点。" : "依次封版、预检、上传到 JFrog、核对，中途不用再点。",
        sum: { num: String(names.length), text: "个版本会上传到 JFrog", note: sealed ? "只含勾选的版本" : pick.skipped.length ? "本层能上传的全部，含旧版本" : "本层全部，含旧版本" },
        more: { label: "查看版本名单", items: names.map(function (n) { return [n, ""]; }) },
        cons: (sealed ? [] : ["封版后，本层内容不能再改。"]).concat(pick.skipped.length ? ["不上传：" + pick.skipped.join("、") + "。"] : [], ["上传到 JFrog 的内容永久保留，本站不会删除 JFrog 上的文件。"]),
        confirmText: "完成并发布"
      }).then(function (ok) { if (ok) startPublish(names); });
    });

    function startPublish(folders) {
      btnPub.disabled = true;
      startErr = "";
      C.api("/api/publish/start", { path: layer, folders: folders }).then(function (d) {
        if (d && d.pipeline) renderPipeline(d.pipeline);
      }).catch(function (err) {
        startErr = err && err.message ? err.message : "启动发布失败";
        if (lastLatest) renderStrip(lastLatest);
      }).finally(function () {
        btnPub.disabled = false;
      });
    }

    C.syncOneClick();
    refreshStatus();
  })();
})();
