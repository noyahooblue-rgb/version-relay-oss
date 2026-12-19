// DEPRECATED (redesign v2): no longer loaded by any page; browse now runs
// web/static/dist/browse.js built from web/src/browse. Kept only because
// Atlas-owned static tests still read this file.

// browse.js — browse page interactions (M5): in-page name filter,
// create-folder dialog, and per-row delete with an undo toast.
// Delete grades follow components.md: a file is grade 1 (light),
// an ordinary folder is grade 2 (file count shown, no typed
// name); a version folder — a directory row on the type-layer
// (parent) listing — is grade 3 via the §2.3 token flow below.
//
// 0.8.2 UI group 1 (contract §3):
//   - levels 0–2 render their directories as cards (server-side,
//     browse.html); once logged in this script fills them from
//     POST /api/space/status: batch counts (level 0), the B1
//     type-layer rows inside each batch card (level 1), the seal
//     capsule + JFrog summary of each type card (level 2);
//   - the project / batch / type-layer deletes (§3.2, levels 1–3)
//     — and the publish page's 「更多 → 删除本层」, moved here
//     from seal.js (R10) — share ONE flow, the space page's:
//     POST /api/space/delete-preview first; blockers → the reasons
//     one per line, no confirm dialog; deletable → the §0.3 typed
//     confirm built from the preview fields only (§5.2, nothing
//     computed) → delete → per-item result card (C.outcomeCard).
//     Refusals branch on code: conflict = delete_blocked
//     (C.isDeleteRefusal), batch_blocked, confirm_mismatch;
//   - dialogs opened from the 「更多」 menu hand focus back to
//     #btn-more (K2, see menuReturn below).
(function () {
  "use strict";
  var C = window.VRC || (window.VRC = {});
  var cfg = window.__VR__ || {};

  function esc(s) { return C.esc(s); }

  // ---------- in-page filter (rows + level 0–2 cards) ----------
  var filter = document.getElementById("entry-filter");
  if (filter) {
    filter.addEventListener("input", function () {
      var q = filter.value.trim().toLowerCase();
      document.querySelectorAll("#entries .frow[data-name], #br-cards [data-card]").forEach(function (row) {
        var name = (row.getAttribute("data-name") || "").toLowerCase();
        row.style.display = !q || name.indexOf(q) >= 0 ? "" : "none";
      });
    });
  }

  // ---------- level 1: newest batch first + 「最新」 (0.8.3 第三批 #8) ----------
  // Batch cards read newest first (2026Q4, 2026Q3, 2026Q2 …):
  // descending by name with numeric collation, so 2026Q10 sorts
  // after 2026Q9. The cards are moved in the DOM (not just
  // visually), so Tab order follows the reading order. 「最新」 sits
  // on the FIRST card, only when the project has more than one
  // batch (components.md §6).
  var batchBox = document.getElementById("br-cards");
  var batchCards = batchBox ? Array.prototype.slice.call(batchBox.querySelectorAll(".br-batch[data-name]")) : [];
  if (batchCards.length) {
    var coll = window.Intl && Intl.Collator ? new Intl.Collator("zh-CN", { numeric: true, sensitivity: "base" }) : null;
    batchCards.sort(function (a, b) {
      var x = a.getAttribute("data-name"), y = b.getAttribute("data-name");
      return coll ? coll.compare(y, x) : (y > x ? 1 : y < x ? -1 : 0);
    });
    batchCards.forEach(function (c) { batchBox.appendChild(c); });
    batchCards.forEach(function (c, i) {
      var tag = c.querySelector(".br-new");
      if (tag) tag.hidden = !(i === 0 && batchCards.length > 1);
    });
  }

  // ---------- B-2（设计一致性批）: 页头「最近更新」 ----------
  // Every card at levels 0–2 carries data-mod (server-rendered
  // YYYY-MM-DD HH:mm:ss, sorts as text); the head shows the max.
  var recentEl = document.getElementById("br-recent");
  if (recentEl) {
    var maxMod = "";
    document.querySelectorAll("#br-cards [data-card][data-mod]").forEach(function (c) {
      var m = c.getAttribute("data-mod") || "";
      if (m > maxMod) maxMod = m;
    });
    if (maxMod) {
      document.getElementById("br-recent-t").textContent = maxMod;
      recentEl.hidden = false;
    }
  }

  // ---------- V-4（设计一致性批）: 文件行按扩展名给图标 ----------
  // The server renders every file tile as data-ft="other"; the
  // type is a pure function of the name, so it is resolved here
  // (zip / doc / xls / pdf / exe → ft-* glyphs, colours come from
  // the --file-* tokens via [data-ft] in app.css).
  var FT_BY_EXT = {
    zip: "zip", rar: "zip", "7z": "zip", tar: "zip", gz: "zip",
    doc: "doc", docx: "doc", txt: "doc", md: "doc",
    xls: "xls", xlsx: "xls", csv: "xls",
    pdf: "pdf", exe: "exe", msi: "exe", bat: "exe", sh: "exe"
  };
  // 0.8.6: a function, so rows swapped in by refreshListing get
  // the same icons.
  function decorateRows(scope) {
    (scope || document).querySelectorAll("#entries .frow[data-name]:not([data-dir])").forEach(function (row) {
      var name = row.getAttribute("data-name") || "";
      var dot = name.lastIndexOf(".");
      if (dot < 0) return;
      var ft = FT_BY_EXT[name.slice(dot + 1).toLowerCase()];
      if (!ft) return;
      var tile = row.querySelector(".tile[data-ft]");
      if (!tile) return;
      tile.setAttribute("data-ft", ft);
      tile.innerHTML = C.icon("ft-" + ft);
    });
  }
  decorateRows();

  if (!cfg.csrf) return; // logged-out: filter + tag only

  // ---------- focus return for dialogs opened from a menu (K2) ----------
  // VR.confirm hands focus back to the element that was focused
  // when it opened. For an item of the 「更多」 menu that element is
  // hidden once the menu closes, so focus fell to <body>. Dialogs
  // opened here pass `returnFocus` (the menu button) — honoured once
  // the 公共部分变更请求 G1-6 lands in app.js — and, until then, the
  // watcher below puts focus on the menu button whenever a dialog
  // closes with focus lost after a menu pick. seal.js's dialogs
  // (unseal / history / legacy release) are covered by the same
  // watcher. Esc inside the menu also returns to its button.
  var moreBtn = document.getElementById("btn-more");
  var moreMenu = document.getElementById("more-menu");
  function menuButtonOf(el) {
    var wrap = el && el.closest && el.closest(".menu-wrap");
    var menu = el && el.closest && el.closest(".menu");
    return wrap && menu ? wrap.querySelector("[data-menu-btn], .user-chip") : null;
  }
  function confirmFrom(trigger, opts) {
    var back = menuButtonOf(trigger) || trigger || null;
    if (back) opts.returnFocus = back;
    return C.confirm(opts).then(function (ok) {
      var a = document.activeElement;
      if (back && back.focus && (!a || a === document.body || (a.closest && a.closest(".menu")))) back.focus();
      return ok;
    });
  }
  if (moreBtn && moreMenu) {
    var pickedFromMenu = false;
    moreMenu.addEventListener("click", function (e) {
      if (e.target.closest && e.target.closest("button, a")) pickedFromMenu = true;
    });
    moreMenu.addEventListener("keydown", function (e) {
      if (e.key === "Escape") moreBtn.focus();
    });
    if (window.MutationObserver) {
      new MutationObserver(function (records) {
        if (!pickedFromMenu) return;
        var closed = records.some(function (r) {
          return Array.prototype.some.call(r.removedNodes, function (n) { return n.classList && n.classList.contains("modal"); });
        });
        if (!closed) return;
        pickedFromMenu = false;
        var a = document.activeElement;
        if (!a || a === document.body || (a.closest && a.closest(".menu"))) moreBtn.focus();
      }).observe(document.body, { childList: true });
    }
  }

  // ---------- pick files / folder ----------
  var pick = document.getElementById("btn-pick-files");
  var fileInput = document.getElementById("file-input");
  if (pick && fileInput) {
    pick.addEventListener("click", function () { fileInput.click(); });
  }
  // The folder picker needs a visible trigger too: #dir-input
  // had none, so folders could only be drag-dropped (walk P2.4).
  var pickDir = document.getElementById("btn-pick-dir");
  var dirInput = document.getElementById("dir-input");
  if (pickDir && dirInput) {
    pickDir.addEventListener("click", function () { dirInput.click(); });
  }

  // ---------- create folder ----------
  var mkdirBtn = document.getElementById("btn-mkdir");
  if (mkdirBtn) {
    mkdirBtn.addEventListener("click", function () {
      // The hint mirrors the server's real rules (store
      // ValidateSegment + handleMkdir): Chinese names are fine
      // at every level except the type layer. The folder being
      // created sits one level below the current directory, so
      // a 2-segment current dir means it becomes a level-3
      // type layer, whose name is whitelisted.
      var dirDepth = cfg.dir ? cfg.dir.split("/").length : 0;
      var placeholder, infoText;
      if (dirDepth === 2) {
        placeholder = "正式版本 或 功能版本";
        infoText = "建在当前目录下。这一层是类型层，名字只能是「正式版本」或「功能版本」。";
      } else {
        placeholder = "可用中文、英文、数字，如 增量包 V1.2";
        infoText = "建在当前目录下。名字可用中文、英文、数字等；不能包含 \\ / : * ? \" &lt; &gt; |，不能以 . 开头，也不能以空格或 . 结尾。";
      }
      var bodyHtml =
        '<label class="lf">文件夹名<span class="field"><input id="mk-name" class="sans" autocomplete="off" placeholder="' + placeholder + '"></span></label>' +
        '<p class="msg info">' + infoText + "</p>";
      var nameEl = null;
      var p = confirmFrom(mkdirBtn, {
        title: "新建文件夹",
        bodyHtml: bodyHtml,
        confirmText: "创建",
        cancelText: "取消"
      });
      setTimeout(function () { nameEl = document.getElementById("mk-name"); }, 0);
      p.then(function (ok) {
        if (!ok) return;
        var name = nameEl ? nameEl.value.trim() : "";
        if (!name) { C.toast("请填写文件夹名", { error: true }); return; }
        var path = (cfg.dir ? cfg.dir + "/" : "") + name;
        C.api("/api/mkdir", { path: path }).then(function () {
          C.toast("已创建文件夹「" + name + "」");
          setTimeout(function () { window.location.reload(); }, 600);
        }).catch(function (e) {
          C.toast("创建失败：" + e.message, { error: true });
        });
      });
    });
  }

  // ---------- row delete with undo ----------
  // Contract §2.3 order (walk suggestion 4): look at
  // preview.blockers FIRST. Non-empty → no confirm dialog, no
  // input; show each blocker's `text` verbatim, branching on its
  // `code` (sealed / delete_blocked / bad_request, §5.2 table).
  // A real-delete refusal answers `delete_blocked` — or, until the
  // backend's code unification lands, the generic `conflict` —
  // and both get the same treatment (roadmap checklist item).
  var BLOCK_TITLE = {
    sealed: "已封版，不能删除",
    delete_blocked: "现在不能删除",
    bad_request: "不能删除"
  };
  function blockerItems(list) { return C.blockerItems(list); }
  function showBlocked(name, items) {
    var codes = items.map(function (b) { return b.code; });
    var title = (codes.indexOf("sealed") >= 0 ? BLOCK_TITLE.sealed
      : codes.indexOf("bad_request") >= 0 && codes.length === 1 ? BLOCK_TITLE.bad_request
      : BLOCK_TITLE.delete_blocked) + "「" + name + "」";
    return C.confirm({
      title: title,
      cons: items.map(function (b) { return b.text; }),
      noCancel: true,
      confirmText: "知道了"
    });
  }
  function isDeleteBlocked(e) { return C.isDeleteRefusal(e); }
  // Version folders (§2.3, token flow): the parent listing's
  // directory rows carry data-del-version. prepare first —
  // blockers (or a missing token) show the reasons and never
  // open the typed-name confirm; only a token-bearing,
  // blocker-free prepare opens the grade-3 confirm, and the
  // delete call returns the token. (Entry restored at 0.8.2
  // UI p2 integration,: removing the level-4 page's own
  // 「删除本版本」 button per had left this
  // flow with no UI driver.)
  function deleteVersionFolder(btn, path, name) {
    var busyToast = null;
    function endBusyToast() {
      if (busyToast) busyToast();
      busyToast = null;
    }
    C.api("/api/delete/prepare", { path: path }).then(function (prep) {
      var blockers = blockerItems(prep && ((prep.preview && prep.preview.blockers) || prep.blockers));
      if (blockers.length || !prep.token) {
        if (!blockers.length) blockers = [{ code: "delete_blocked", text: "服务器没有给出删除令牌，请稍后再试" }];
        showBlocked(name, blockers);
        return null;
      }
      var pv = prep.preview || prep;
      var count = pv.file_count || prep.file_count || 0;
      var keep = pv.trash_retention_days ? "回收区保留 " + pv.trash_retention_days + " 天，期间可以恢复。" : "删除后保留一段时间，期间可以恢复。";
      var cons = ["里面共有 " + count + " 个文件，一并移入回收区。", keep].concat(pv.reseal_note ? [pv.reseal_note] : []).concat(pv.remote_note ? [pv.remote_note] : []);
      var confirmTarget = prep.name || name;
      return C.confirm({
        title: "删除版本文件夹「" + name + "」？",
        level: 3,
        cons: cons,
        bodyHtml:
          '<div class="lf" style="margin-top:10px">' +
          '<label for="vr-delete-reason">删除原因（必填）</label>' +
          '<span class="field"><textarea id="vr-delete-reason" class="sans" rows="2" placeholder="请填写删除原因（将写入审计日志）"></textarea></span>' +
          "</div>",
        confirmText: "删除本版本",
        danger: true,
        requireText: confirmTarget,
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
        return C.api("/api/delete", { path: path, token: prep.token, confirm_name: confirmTarget, reason: res.reason });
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
      var row = btn.closest(".frow");
      if (row) row.remove();
      C.toast("已移入回收区");
      // The JFrog folder cards list the same folder; reload
      // so both listings agree.
      setTimeout(function () { window.location.reload(); }, 600);
    }).catch(function (e) {
      endBusyToast();
      if (isDeleteBlocked(e) || C.code(e) === "sealed") {
        showBlocked(name, [{ code: C.code(e) === "sealed" ? "sealed" : "delete_blocked", text: e.message }]);
        return;
      }
      C.toast("删除失败：" + e.message, { error: true });
    });
  }
  // 0.8.6: a named binder, so delete buttons on rows swapped in by
  // refreshListing are wired too (the call is after the function).
  function bindDelete(btn) {
    btn.addEventListener("click", function () {
      var path = btn.getAttribute("data-del-path");
      var name = btn.getAttribute("data-del-name");
      var isDir = btn.getAttribute("data-del-dir") === "1";
      if (btn.getAttribute("data-del-version") === "1") {
        deleteVersionFolder(btn, path, name);
        return;
      }
      C.api("/api/fs/delete/prepare", { path: path }).then(function (prep) {
        var blockers = blockerItems(prep && ((prep.preview && prep.preview.blockers) || prep.blockers));
        if (blockers.length) {
          showBlocked(name, blockers);
          return null;
        }
        // Unified preview fields (§5.2): the dialog says what the
        // server says — retention days and the remote note — and
        // computes nothing itself.
        var pv = prep.preview || prep;
        var count = pv.file_count || prep.file_count || 0;
        var keep = pv.trash_retention_days ? "回收区保留 " + pv.trash_retention_days + " 天，期间可以恢复。" : "删除后保留一段时间，期间可以恢复。";
        if (!isDir) {
          // V-5（设计一致性批，components.md §11）：单文件删除是轻级，
          // 用行内气泡确认（焦点默认在「取消」），不用居中弹窗。
          return C.popconfirm(btn, {
            text: "删除文件「" + name + "」？文件会移入回收区。" + keep + (pv.remote_note ? pv.remote_note + "。" : ""),
            confirmText: "删除",
            danger: true,
            label: "删除文件「" + name + "」？"
          }).then(function (ok) {
            if (!ok) return null;
            return C.api("/api/fs/delete", { path: path });
          });
        }
        var opts = {
          title: "删除文件夹「" + name + "」？",
          level: 2,
          cons: ["里面共有 " + count + " 个文件，一并移入回收区。", keep].concat(pv.remote_note ? [pv.remote_note] : []),
          confirmText: "移入回收区",
          danger: true
        };
        return C.confirm(opts).then(function (ok) {
          if (!ok) return null;
          return C.api("/api/fs/delete", { path: path });
        });
      }).then(function (resp) {
        if (!resp) return;
        var row = btn.closest(".frow");
        if (row) row.remove();
        C.toast("已移入回收区", {
          icon: "trash", tone: "idle",
          undo: function () {
            C.api("/api/trash/restore", { session: resp.trash_session }).then(function () {
              C.toast("已恢复");
              setTimeout(function () { window.location.reload(); }, 600);
            }).catch(function (e) {
              C.toast("恢复失败：" + e.message, { error: true });
            });
          }
        });
        afterLocalChange();
      }).catch(function (e) {
        if (isDeleteBlocked(e) || C.code(e) === "sealed") {
          showBlocked(name, [{ code: C.code(e) === "sealed" ? "sealed" : "delete_blocked", text: e.message }]);
          return;
        }
        C.toast("删除失败：" + e.message, { error: true });
      });
    });
  }
  document.querySelectorAll("[data-del-path]").forEach(bindDelete);

  // ---------- 0.8.6 B5 / E: re-read the listing after the files changed ----------
  // Pages are server-rendered, so after an upload landed or a row
  // was deleted the numbers around it (row sizes and times, the
  // folder / file counts, the top-bar usage) stayed old until F5.
  // refreshListing asks the server for this same page again and
  // takes over just the file table (#entries) and the top-bar
  // usage capsule, then repeats the load-time passes for the new
  // rows (icons, times, units, 上传人 cells, delete buttons, the
  // search filter). Resolves "ok", "busy" (a refresh is running;
  // another follows), or "structure" — the page changed between
  // its empty state and a table, which a swap cannot express: the
  // caller reloads instead. Failures resolve "failed", silently.
  var listingBusy = false;
  var listingAgain = false;
  C.refreshListing = function () {
    if (listingBusy) { listingAgain = true; return Promise.resolve("busy"); }
    listingBusy = true;
    return C.fetchPageDoc().then(function (doc) {
      var cur = document.getElementById("entries");
      var fresh = doc.getElementById("entries");
      if (!!cur !== !!fresh) return "structure";
      if (cur) {
        cur.innerHTML = fresh.innerHTML;
        decorateRows(cur);
        C.retime(cur);
        C.fixUnits(cur);
        cur.querySelectorAll("[data-del-path]").forEach(bindDelete);
        C.fillUploaders();
        if (filter && filter.value) filter.dispatchEvent(new Event("input"));
      }
      C.refreshSpaceCap(doc);
      C.recount();
      return "ok";
    }).catch(function () { return "failed"; }).then(function (res) {
      listingBusy = false;
      if (listingAgain) { listingAgain = false; return C.refreshListing(); }
      return res;
    });
  };
  // A deleted file / folder: the row goes at once; the rest of the
  // page (counts, usage, a type layer's cards) is re-read.
  function afterLocalChange() {
    C.refreshListing();
    if (C.refreshLayerPage) C.refreshLayerPage();
  }

  // ---------- levels 0–2: space/status fills the cards (§3.1 step ②, B1) ----------
  var SEAL_TEXT = { sealed: "已封版", unsealed: "未封版", sealing: "封版中", abnormal: "封版异常" };
  var SEAL_TONE = { sealed: "sealed", unsealed: "pending", sealing: "progress", abnormal: "danger" };
  // G-3（设计一致性批）：悬停说明逐字取原型 STATUS 字典（build.py）。
  var SEAL_TIP = {
    sealed: "内容已锁定，文件与封版清单一致，可以放心下载。管理员下一步：上传到 JFrog。",
    unsealed: "内容还可以修改。改完在发布页点「封版」，封版后才能上传 JFrog。",
    sealing: "正在计算校验值，期间不能修改；页面可以照常浏览。",
    abnormal: "有文件和封版清单对不上，内容按锁定处理，暂停上传 JFrog。恢复原文件后点「校验完整性」，或整层解封。"
  };
  // The open lock / warning triangle now come from the shared set
  // (app.js VR.ICON_PATHS: unlock since g1 CR-4 — its glyph became
  // the prototype's in the consistency pass, G-14 — and
  // alert-triangle); the page-local copies are gone.
  function sealCap(st) {
    var icon = st === "sealed" ? C.icon("lock") : st === "sealing" ? '<span class="spin-dot"></span>' : st === "abnormal" ? C.icon("alert-triangle") : C.icon("unlock");
    return C.cap(SEAL_TONE[st] || "idle", SEAL_TEXT[st] || st, {
      icon: icon,
      tip: SEAL_TIP[st] || "",
      tipTitle: SEAL_TEXT[st] || ""
    });
  }
  function typeTone(name) { return name === "正式版本" ? "formal" : "feature"; }
  // B1 type row (0.8.3 第三批 #9 / #10, prototype browse): name,
  // 「N 个版本 · 大小」 and the seal capsule; a layer carrying 0.7.0
  // seals shows 「旧版封版（N 个）」; a JFrog capsule appears ONLY
  // while the layer is in progress or needs work (an un-uploaded
  // layer gets no extra capsule). The row renders at once from
  // space/status: name, seal state and — #10 — the layer row's
  // `legacy_seal_count` (integer, 0 = none; same source as
  // layer-status len(legacy_seals); the ONLY source read for the
  // 旧版封版 capsule). fillTypeRow then adds the per-layer facts
  // from two existing interfaces:
  //   POST /api/seal/layer-status  folders.length → N 个版本,
  //                                total_size → 大小,
  //                                state (fresher seal state);
  //   POST /api/jfrog/latest       layer_summary_key decides the
  //                                JFrog capsule (never the Chinese
  //                                text, §0.2); layer_summary is
  //                                its text.
  // The capsules carry no tooltip: the row is a link, and a
  // focusable capsule inside it would be a nested Tab stop; the
  // capsule text is part of the link's name.
  var JF_CAP = {
    in_progress: { tone: "progress", icon: '<span class="spin-dot"></span>' },
    needs_work: { tone: "pending", icon: C.icon("alert") }
  };
  function legacyCap(n) {
    return C.cap("legacy", "旧版封版（" + n + " 个）", { icon: C.icon("lock-old") });
  }
  function legacyCount(l) {
    var n = Number(l && l.legacy_seal_count);
    return n > 0 ? Math.floor(n) : 0;
  }
  // 旧版封版 takes the place of 「未封版」 (prototype row: one
  // capsule); a sealed / sealing / abnormal state still shows.
  function rowSealCaps(st, legacyN) {
    return legacyN > 0 && st === "unsealed" ? legacyCap(legacyN)
      : sealCap(st) + (legacyN > 0 ? legacyCap(legacyN) : "");
  }
  function typeRow(l) {
    var st = l.seal_state || "unsealed";
    return '<a class="type-row" href="' + esc(C.browseHref(l.rel)) + '" data-tone="' + typeTone(l.name) + '" data-layer="' + esc(l.rel) + '">' +
      '<span class="bar"></span><div class="grow"><div class="name">' + esc(l.name) + "</div>" +
      '<div class="sub" data-sub></div></div>' +
      '<span class="br-caps" data-caps>' + rowSealCaps(st, legacyCount(l)) + "</span>" +
      '<span class="chev">' + C.icon("chev", "i-sm") + "</span></a>";
  }
  function fillTypeRow(row, l) {
    var subEl = row.querySelector("[data-sub]");
    var capsEl = row.querySelector("[data-caps]");
    var ls = null, latest = null;
    return Promise.all([
      C.api("/api/seal/layer-status", { path: l.rel }).then(function (r) { ls = r; }, function () {}),
      C.api("/api/jfrog/latest", { path: l.rel }).then(function (r) { latest = r; }, function () {})
    ]).then(function () {
      if (ls && subEl) {
        var n = (ls.folders || []).length;
        subEl.textContent = n + " 个版本" + (typeof ls.total_size === "number" ? " · " + C.fmtSize(ls.total_size) : "");
      }
      var st = (ls && ls.state) || l.seal_state || "unsealed";
      var html = rowSealCaps(st, legacyCount(l));
      var jf = latest && JF_CAP[latest.layer_summary_key];
      if (jf) {
        var text = latest.layer_summary || "";
        if (text.indexOf("JFrog") < 0) text = "JFrog " + text;
        html += C.cap(jf.tone, text, { icon: jf.icon });
      }
      if (capsEl) capsEl.innerHTML = html;
    });
  }
  // At most 4 rows fetch at a time (a project page can carry many
  // batches; each row costs two small requests).
  function fillTypeRows(jobs) {
    var i = 0;
    function next() {
      if (i >= jobs.length) return Promise.resolve();
      var j = jobs[i++];
      return fillTypeRow(j.row, j.layer).then(next);
    }
    var lanes = [];
    for (var k = 0; k < Math.min(4, jobs.length); k++) lanes.push(next());
    return Promise.all(lanes);
  }
  var cardsEl = document.getElementById("br-cards");
  if (cardsEl && cfg.depth < 3) {
    C.api("/api/space/status", {}).then(function (st) {
      var batches = st.batches || [];
      if (cfg.depth === 0) {
        var perProject = {};
        batches.forEach(function (b) { perProject[b.project] = (perProject[b.project] || 0) + 1; });
        cardsEl.querySelectorAll(".br-proj[data-name]").forEach(function (card) {
          var n = perProject[card.getAttribute("data-name")] || 0;
          var el = card.querySelector("[data-stats]");
          if (el) el.textContent = n + " 个批次";
        });
      } else if (cfg.depth === 1) {
        var byRel = {};
        batches.forEach(function (b) { byRel[b.rel] = b; });
        var jobs = [];
        // Cards are already in newest-first order (#8), so the
        // newest batches fill first.
        cardsEl.querySelectorAll(".br-batch[data-rel]").forEach(function (card) {
          var b = byRel[card.getAttribute("data-rel")];
          var types = card.querySelector("[data-types-for]");
          var stats = card.querySelector("[data-stats]");
          if (stats && b && typeof b.size === "number") stats.textContent = C.fmtSize(b.size);
          if (!types) return;
          var layers = ((b && b.layers) || []).slice().sort(function (x, y) {
            return (x.name === "正式版本" ? 0 : 1) - (y.name === "正式版本" ? 0 : 1);
          });
          types.innerHTML = layers.length ? layers.map(typeRow).join("") : '<p class="br-note">还没有类型层</p>';
          var rows = types.querySelectorAll(".type-row");
          layers.forEach(function (l, i) { if (rows[i]) jobs.push({ row: rows[i], layer: l }); });
        });
        fillTypeRows(jobs);
      } else {
        var mine = null;
        batches.forEach(function (b) { if (b.rel === cfg.dir) mine = b; });
        ((mine && mine.layers) || []).forEach(function (l) {
          var capEl = cardsEl.querySelector('[data-seal-for="' + cssEsc(l.rel) + '"]');
          if (capEl) capEl.innerHTML = sealCap(l.seal_state || "unsealed");
          var jf = cardsEl.querySelector('[data-jf-for="' + cssEsc(l.rel) + '"]');
          if (jf && l.jfrog_summary) { jf.textContent = "JFrog：" + l.jfrog_summary; jf.hidden = false; }
        });
      }
    }).catch(function () {
      // Without the status the cards keep their server-rendered
      // content; drop the type-row placeholders.
      cardsEl.querySelectorAll("[data-types-for]").forEach(function (t) { t.innerHTML = ""; });
    });
  }
  function cssEsc(v) { return window.CSS && CSS.escape ? CSS.escape(v) : String(v).replace(/["\\]/g, "\\$&"); }

  // ---------- project / batch / type-layer delete (§3.2 levels 1–3, R10) ----------
  var LEVEL = {
    project: { type: "项目", url: "/api/space/delete-project", kind: "project_blocked" },
    batch: { type: "批次", url: "/api/space/delete-batches", kind: "batch_preview_blocked" },
    layer: { type: "类型层", url: "/api/space/delete-layer", kind: "layer_blocked" }
  };
  var outcomeEl = document.getElementById("delete-outcome");
  var lastTrigger = null;
  function setOutcome(html) {
    if (!outcomeEl) return;
    outcomeEl.innerHTML = html || "";
    if (!html) return;
    var first = outcomeEl.querySelector("[data-outcome-close]");
    if (outcomeEl.scrollIntoView) outcomeEl.scrollIntoView({ block: "nearest" });
    if (first) first.focus();
  }
  if (outcomeEl) {
    outcomeEl.addEventListener("click", function (e) {
      if (!e.target.closest || !e.target.closest("[data-outcome-close]")) return;
      outcomeEl.innerHTML = "";
      var back = lastTrigger && document.contains(lastTrigger) ? (menuButtonOf(lastTrigger) || lastTrigger) : null;
      if (back && back.focus) back.focus();
    });
  }
  // `blockers` ({code, text}) is the source of truth; the legacy
  // single-string `blocker` is only a fallback (same as space.js).
  function rowBlockers(row) {
    var list = C.blockerItems(row && row.blockers);
    if (!list.length && row && row.blocker) list = [{ code: "delete_blocked", text: row.blocker }];
    return list;
  }
  function reasonRows(list) {
    return '<ul class="outcome-rows">' + list.map(function (b) {
      return '<li data-code="' + esc(b.code || "") + '"><span class="o-why">' + esc(b.text) + "</span></li>";
    }).join("") + "</ul>";
  }
  function resultsCard(rel, name, ok, why) {
    return C.outcomeCard({
      kind: "results",
      tone: ok ? "sealed" : "pending",
      title: "删除结果",
      closeLabel: "关闭删除结果",
      bodyHtml: '<ul class="outcome-rows"><li data-rel="' + esc(rel) + '" data-ok="' + (ok ? "1" : "0") + '"><span class="o-name">' + esc(name) + "</span>" +
        (ok ? C.cap("sealed", "已移入回收区", { icon: C.icon("check", "i-sm") })
            : C.cap("danger", "未删除", { icon: C.icon("x", "i-sm") }) + '<span class="o-why">' + esc(why) + "</span>") + "</li></ul>" +
        (ok ? '<p class="muted t13">保留期内可以在<a href="/settings/space">空间管理</a>的回收区恢复；恢复后其下类型层为未封版。</p>' : "")
    });
  }
  function errorCard(title, text) {
    return C.outcomeCard({ kind: "error", blocked: true, title: title, bodyHtml: '<p class="o-why">' + esc(text) + "</p>" });
  }
  // 409 batch_blocked: every blocked item with its
  // reason; nothing was deleted. The browse page deletes one batch
  // at a time, so there is never a remainder to retry — the space
  // page's 「去掉这 N 项后继续删除其余」 does not apply here.
  function batchBlockedCard(blocked) {
    return C.outcomeCard({
      kind: "batch_blocked",
      blocked: true,
      title: "以下 " + blocked.length + " 项刚刚变为不可删除，整批未删除",
      bodyHtml: '<ul class="outcome-rows">' + blocked.map(function (b) {
        var why = b.reason || (C.blockerItems(b.blockers)[0] || {}).text || "";
        return '<li data-rel="' + esc(b.path) + '" data-code="' + esc(b.code || "") + '"><span class="o-name">' + esc(b.path) + '</span><span class="o-why">' + esc(why) + "</span></li>";
      }).join("") + '</ul><p class="muted t13">所选批次当前不能删除，什么也没有删。</p>'
    });
  }
  function recount() {
    document.querySelectorAll("[data-count-of]").forEach(function (el) {
      try { el.textContent = String(document.querySelectorAll(el.getAttribute("data-count-of")).length); } catch (e) {}
    });
  }
  function afterDeleted(rel) {
    if (rel === cfg.dir) {
      // The publish page deleted its own layer: back to the batch.
      setTimeout(function () { window.location.href = C.browseHref(rel.split("/").slice(0, -1).join("/")); }, 1600);
      return;
    }
    var card = cardsEl && cardsEl.querySelector('[data-card][data-rel="' + cssEsc(rel) + '"]');
    if (card) card.remove();
    recount();
    C.refreshChrome(); // 0.8.6 E: the top-bar usage no longer counts what was deleted
  }
  var deleting = false;
  function spaceDelete(level, rel, name, trigger) {
    if (deleting) return Promise.resolve();
    deleting = true;
    lastTrigger = trigger;
    if (outcomeEl) outcomeEl.innerHTML = "";
    var L = LEVEL[level];
    return C.api("/api/space/delete-preview", { batches: [rel] }).then(function (p) {
      var row = null;
      (p.batches || []).forEach(function (r) { if (r.rel === rel) row = r; });
      var list = rowBlockers(row);
      if (list.length) {
        setOutcome(C.outcomeCard({ kind: L.kind, blocked: true, title: L.type + "「" + name + "」现在不能删除", bodyHtml: reasonRows(list) }));
        return null;
      }
      return confirmSpaceDelete(level, rel, name, row || {}, trigger);
    }, function () {
      // Preview failed: fall through to the dialog — the real delete
      // still judges (same fallback as the space page).
      return confirmSpaceDelete(level, rel, name, {}, trigger);
    }).then(function () { deleting = false; }, function () { deleting = false; });
  }
  function confirmSpaceDelete(level, rel, name, row, trigger) {
    var L = LEVEL[level];
    var what = row.type || L.type;
    var need = row.name || name;
    var size = typeof row.total_size === "number" ? row.total_size : row.size_bytes;
    // Only server fields (§5.2); sizes are formatted, never summed.
    var cons = [];
    cons.push(typeof row.file_count === "number"
      ? "里面共有 " + row.file_count + " 个文件" + (typeof size === "number" ? "（" + C.fmtSize(size) + "）" : "") + "，一并移入回收区。"
      : "整个" + what + "移入回收区。");
    if (level === "project") cons.push("删除项目会连带其下全部批次。");
    if (row.sealed_layers > 0) cons.push("其中有 " + row.sealed_layers + " 个已封版类型层：整删是允许的例外，不要求先解封，封版记录归档。");
    cons.push((row.trash_retention_days ? "回收区保留 " + row.trash_retention_days + " 天，期间可以恢复。" : "删除后先进回收区，期间可以恢复。") +
      (row.restore_note ? row.restore_note + "。" : ""));
    cons.push(row.remote_note || "本地删除不影响 JFrog 上已上传的内容。");
    return confirmFrom(trigger, {
      title: "删除" + what + "「" + need + "」？",
      level: 3,
      cons: cons,
      confirmText: "删除" + what,
      danger: true,
      requireText: need
    }).then(function (ok) {
      if (!ok) return null;
      var body = level === "batch" ? { batches: [rel], confirm: need } : { path: rel, confirm: need };
      return C.api(L.url, body).then(function (resp) {
        var why = level === "batch" && resp && resp.results ? resp.results[rel] : "ok";
        var done = why === undefined || why === "ok";
        setOutcome(resultsCard(rel, need, done, done ? "" : why));
        if (done) afterDeleted(rel);
      }, function (e) {
        var c = C.code(e);
        if (c === "batch_blocked") { setOutcome(batchBlockedCard((e.body && e.body.blocked) || [])); return; }
        if (C.isDeleteRefusal(e)) { setOutcome(resultsCard(rel, need, false, e.message)); return; }
        if (c === "confirm_mismatch") { setOutcome(errorCard("确认文字不一致，未删除", e.message)); return; }
        setOutcome(errorCard("删除" + what + "失败", e.message));
      });
    });
  }
  document.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-space-del]");
    if (!b) return;
    spaceDelete(b.getAttribute("data-space-del"), b.getAttribute("data-del-rel"), b.getAttribute("data-del-name"), b);
  });
  // Publish page 「更多 → 删除本层」 (R10): moved here from seal.js so
  // every level of browse.html runs the one flow above.
  var deleteLayerBtn = document.getElementById("btn-delete-layer");
  if (deleteLayerBtn && cfg.dir) {
    deleteLayerBtn.addEventListener("click", function () {
      spaceDelete("layer", cfg.dir, cfg.layerName || cfg.dir.split("/").pop(), deleteLayerBtn);
    });
  }

  // ---------- version-folder page: layer state + this folder's JFrog status ----------
  // Contract §2.1 steps 2–3. The read-only rendering already
  // follows the server-side layer state; layer-status `frozen`
  // is re-read so a page rendered just before a seal / unseal
  // reloads once instead of offering entries the server would
  // refuse. The JFrog capsule shows this folder's folder_status.
  if (cfg.depth === 4 && cfg.layer && cfg.typeValid) {
    var folder = cfg.dir.split("/").pop();
    var capEl = document.getElementById("vf-jfrog-cap");
    // 0.8.6 E: both checks ran once, at page load — a layer sealed
    // or unsealed in another window, or a JFrog upload that started
    // or finished, never showed here without F5. They now repeat
    // every 20 s while the page is in the foreground (and when it
    // comes back to the foreground); the reload below is still
    // limited to once per 15 s.
    // The whole-page reload goes through C.autoReload (app.js): not
    // while the user is typing, has a dialog / drawer open or boxes
    // ticked. Held back, it is remembered and this beat carries it
    // out once the page is quiet (the capsule below keeps being
    // re-read meanwhile).
    function checkVersionPage() {
      if (C.hasPendingReload() && C.flushPendingReload()) return;
      C.api("/api/seal/layer-status", { path: cfg.layer }).then(function (st) {
        var renderedFrozen = cfg.layerState !== "unsealed";
        if (!!st.frozen === renderedFrozen) return;
        var key = "vr-frozen-reload:" + cfg.dir;
        var last = 0;
        try { last = Number(sessionStorage.getItem(key)) || 0; } catch (e) {}
        if (Date.now() - last < 15000) return; // reload at most once per 15s
        C.autoReload("layer-frozen", function () {
          try { sessionStorage.setItem(key, String(Date.now())); } catch (e) {}
          C.toast("所属类型层的封版状态已变化，正在刷新本页");
        }, 900);
      }).catch(function () {});
      if (capEl) {
        C.api("/api/jfrog/latest", { path: cfg.layer }).then(function (l) {
          var fs = (l.folder_status || []).filter(function (f) { return f.name === folder; })[0];
          // 0.8.3 第三批尾批 (f78adf3): tone by the stable
          // status_key, text from status_text; the old Chinese
          // `status` field is no longer read (the server fills
          // status_text on every folder_status row). 失败（无法判定）
          // and 已中断 are outcome words outside the key table, so
          // they keep their text match.
          var text = fs && fs.status_text;
          if (!text) return;
          var KEY_TONE = { uploaded: "uploaded", blocked: "danger", failed_retry: "danger", extra: "extra", stopped: "pending", stale: "pending" };
          var TEXT_TONE = { "失败（无法判定）": "danger", "已中断": "pending" };
          var tone = fs.active_phase ? "progress"
            : KEY_TONE[fs.status_key] || TEXT_TONE[text] || "idle";
          capEl.setAttribute("data-tone", tone);
          capEl.textContent = "JFrog：" + text;
          if (fs.last_result) { capEl.setAttribute("data-tip", fs.last_result); capEl.setAttribute("tabindex", "0"); }
          capEl.hidden = false;
        }).catch(function () {});
      }
    }
    checkVersionPage();
    setInterval(function () { if (!document.hidden) checkVersionPage(); }, 20000);
    document.addEventListener("visibilitychange", function () { if (!document.hidden) checkVersionPage(); });
  }
})();
