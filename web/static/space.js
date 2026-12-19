// DEPRECATED (redesign v2): no longer loaded by any page; /settings/space now
// runs web/static/dist/space.js built from web/src/space. Kept only because
// Atlas-owned static tests still read this file.

// space.js — 空间管理 page (contract §5; 0.8.2 UI batch, page 3).
//
// Usage + limit, low-space / probe-failure hints driven by the
// status fields the backend serves (never by constants), the F4
// multi-select batch cleanup, single-layer deletion, archive
// records and the trash (list / restore / empty).
//
// F4 (§5.2):
//   - On every load the page asks POST /api/space/delete-preview
//     for ALL listed batches: a row whose `blockers` is non-empty
//     is greyed and cannot be ticked, its reasons listed one by
//     one ({code, text}: branch on code, show text verbatim).
//   - Every selection change re-asks delete-preview for the
//     ticked set; the floating bar shows ONLY server fields:
//     total_bytes (deletable items only), used_bytes,
//     used_after_bytes, quota_bytes / quota_set. The page never
//     adds or subtracts sizes itself.
//   - 「删除所选…」 always re-previews first, then opens the §0.3
//     typed confirm (one batch → its name, several → 「删除」) with
//     the C6 copy verbatim, then POST /api/space/delete-batches.
//   - 200 {results} → one line per batch (ok or its reason); no
//     「已删除 N 个」 roll-up anywhere.
//   - 409 batch_blocked → 「以下 N 项刚刚变为不可删除」 + each
//     blocked[].path / reason; when other items remain, the button
//     「去掉这 N 项后继续删除其余」 drops them and runs preview +
//     confirm AGAIN (the typed confirm must be re-entered — the
//     earlier confirmation is never re-sent).
//   - Delete refusals: `conflict` and `delete_blocked` are handled
//     the same (two-code period, roadmap checklist).
(function () {
  "use strict";
  var C = window.VRC || (window.VRC = {});
  var cfg = window.__VR__ || {};
  var isAdmin = !!cfg.isAdmin;

  var GIB = 1073741824;
  // Icons come from the shared set (app.js VR.icon, 公共部分批).
  var ICON = {
    info: C.icon("alert-circle"),
    lock: C.icon("lock", "i-sm"),
    stop: C.icon("ban", "i-sm"),
    ok: C.icon("check", "i-sm"),
    x: C.icon("x", "i-sm"),
    folder: C.icon("folder"),
    trash: C.icon("trash"),
    file: C.icon("file-plain"),
    ck: C.CHECK_SVG
  };
  var SEAL_TEXT = { sealed: "已封版", unsealed: "未封版", sealing: "封版中", abnormal: "封版异常" };
  var SEAL_TONE = { sealed: "sealed", unsealed: "pending", sealing: "progress", abnormal: "danger" };

  function esc(s) { return C.esc(s); }
  function code(e) { return C.code(e); }
  function baseName(rel) { var s = String(rel).split("/"); return s[s.length - 1]; }
  // GB display (§0.1: sizes are bytes, the page converts for
  // display). GiB, matching the limit input's unit.
  function fmtGB(bytes) {
    var n = Number(bytes) || 0;
    if (n <= 0) return "0";
    var g = n / GIB;
    if (g < 0.01) return "< 0.01";
    return g >= 100 ? String(Math.round(g)) : g.toFixed(2);
  }
  function isDeleteRefusal(e) { return C.isDeleteRefusal(e); }

  function banner(tone, html) {
    return '<div class="banner section" data-tone="' + tone + '">' + ICON.info + "<p>" + html + "</p></div>";
  }

  // ---------- state ----------
  var batches = [];        // space/status batches
  var blockedOf = {};      // rel -> [{code, text}] from the latest previews
  var sel = {};            // rel -> true (ticked)
  var preview = null;      // latest selection preview
  var previewKey = "";     // selection it answers
  var previewSeq = 0;
  var trashKinds = {};     // trash session -> "batch" | "layer" (archives)

  // ---------- usage ----------
  function renderStatus(st) {
    var alerts = "";
    if (st.disk_unknown) {
      alerts += banner("pending", "<b>暂时无法确认磁盘空间</b>，请联系系统管理员。新的上传可能会被暂时拒绝。");
    } else if (st.low_space) {
      alerts += banner("pending", "<b>磁盘剩余空间偏低</b>（剩余 " + C.fmtSize(st.disk_free) +
        "，已低于两倍安全边际 " + C.fmtSize((st.safety_margin || 0) * 2) + "），请尽快清理或扩容。");
    }
    if (st.alert === "over") {
      alerts += banner("danger", "<b>已超过存储上限</b>：新的上传会被拒绝，先清理或调高上限。");
    } else if (st.alert === "warn") {
      alerts += banner("pending", "<b>用量已超过上限的 90%</b>，请留意。");
    }
    if (!st.trash_same_volume) {
      alerts += banner("danger", "<b>回收区与数据区不在同一磁盘卷</b>，删除与恢复可能异常，请联系系统管理员。");
    }
    document.getElementById("space-alerts").innerHTML = alerts;

    var bar = document.getElementById("space-bar");
    var frac = st.limit_set && st.limit > 0 ? Math.min(1, st.used / st.limit) : 0;
    bar.querySelector("i").style.setProperty("--v", String(frac));
    bar.setAttribute("aria-valuenow", String(Math.round(frac * 100)));
    bar.setAttribute("data-tone", st.alert === "over" ? "danger" : st.alert === "warn" ? "pending" : "progress");
    document.getElementById("space-numbers").innerHTML =
      "已用 <strong>" + C.fmtSize(st.used) + "</strong>" +
      (st.limit_set ? " / 上限 " + C.fmtSize(st.limit) : "（未设上限）") +
      " · 预留中 " + C.fmtSize(st.reserved) +
      " · 回收区占用 " + C.fmtSize(st.trash_size) +
      (st.disk_unknown ? "" : " · 磁盘剩余 " + C.fmtSize(st.disk_free));
    document.getElementById("space-retention").textContent =
      "删除的内容保留 " + (st.trash_retention_days || 7) + " 天后自动清除（回收区里的不计入用量；磁盘空间要清空回收区后才释放）。";
    var li = document.getElementById("limit-input");
    if (li && document.activeElement !== li) {
      li.value = st.limit_set ? String(Math.round(st.limit / GIB * 100) / 100) : "";
    }
    batches = st.batches || [];
    var present = {};
    batches.forEach(function (b) { present[b.rel] = true; });
    Object.keys(sel).forEach(function (r) { if (!present[r]) delete sel[r]; });
    renderArchives(st.archives || []);
    renderBatches();
    refreshBlocked();
  }

  // ---------- batch cards ----------
  function blockerList(list, id) {
    var items = (list || []).map(function (b) {
      var c = b.code || "";
      var tone = c === "sealed" ? "sealed" : c === "bad_request" ? "danger" : "pending";
      return '<li data-code="' + esc(c) + '" data-tone="' + tone + '">' +
        (c === "sealed" ? ICON.lock : ICON.stop) + "<span>" + esc(b.text) + "</span></li>";
    }).join("");
    var hasSealed = (list || []).some(function (b) { return b.code === "sealed"; });
    return '<div class="blockers" id="' + id + '"><p class="blk-title">' +
      (hasSealed ? "已封版，不能删除：" : "现在不能删除这个批次：") + "</p><ul>" + items + "</ul></div>";
  }
  function layerRow(l) {
    var st = l.seal_state || "unsealed";
    return '<div class="type-row" data-tone="' + (l.name === "正式版本" ? "formal" : "feature") + '">' +
      '<span class="bar"></span><span class="grow"><span class="name">' + esc(l.name) + "</span>" +
      '<span class="sub layer-sub"><span class="cap" data-tone="' + (SEAL_TONE[st] || "idle") + '">' + esc(SEAL_TEXT[st] || st) + "</span>" +
      (l.jfrog_summary ? '<span class="jf">JFrog：' + esc(l.jfrog_summary) + "</span>" : "") + "</span></span>" +
      (isAdmin ? '<button type="button" class="btn btn-del btn-sm" data-del-layer="' + esc(l.rel) + '" data-layer-name="' + esc(l.name) + '">删除本层…</button>' : "") + "</div>";
  }
  function renderBatches() {
    var el = document.getElementById("batch-list");
    var focusRel = document.activeElement && document.activeElement.classList &&
      document.activeElement.classList.contains("bsel") ? document.activeElement.value : null;
    if (!batches.length) {
      el.innerHTML = '<div class="card empty"><div class="art" data-tone="idle">' + ICON.folder + '</div><h3>还没有批次</h3><p>上传文件后，用量会按项目 / 批次汇总到这里。</p></div>';
      renderBar();
      return;
    }
    el.innerHTML = batches.map(function (b, i) {
      var blocked = blockedOf[b.rel] && blockedOf[b.rel].length;
      if (blocked) delete sel[b.rel];
      var picked = !!sel[b.rel];
      var blkId = "blk-" + i;
      return '<article class="card batch-card' + (blocked ? " is-blocked" : "") + (picked ? " is-picked" : "") + '" data-batch="' + esc(b.rel) + '">' +
        "<header>" +
        (isAdmin ? '<label class="check" data-tip="' + (blocked ? "不能勾选：见下方原因" : "") + '"><input type="checkbox" class="bsel" value="' + esc(b.rel) + '"' +
          (blocked ? ' disabled aria-describedby="' + blkId + '"' : "") + (picked ? " checked" : "") +
          ' aria-label="选择批次 ' + esc(b.project + " / " + b.batch) + '">' + ICON.ck + "</label>" : "") +
        '<span class="tile" data-ft="folder">' + ICON.folder + "</span>" +
        '<div class="grow"><h3>' + esc(b.batch) + '</h3><p class="stats">' + esc(b.project) + " · " +
        C.fmtSize(b.size) + (C.fmtTimeCard(b.updated) ? " · 最近更新 " + esc(C.fmtTimeCard(b.updated)) : "") + "</p></div>" +
        (!isAdmin || blocked ? "" : '<button type="button" class="btn btn-del btn-sm" data-del-batch="' + esc(b.rel) + '">删除整个批次…</button>') +
        "</header>" +
        (blocked ? blockerList(blockedOf[b.rel], blkId) : "") +
        (b.layers || []).map(layerRow).join("") +
        "</article>";
    }).join("");
    if (focusRel !== null) {
      var again = el.querySelector('.bsel[value="' + cssEsc(focusRel) + '"]');
      if (again && !again.disabled) again.focus();
    }
    renderBar();
  }
  function cssEsc(s) { return window.CSS && CSS.escape ? CSS.escape(s) : String(s).replace(/"/g, '\\"'); }

  var listEl = document.getElementById("batch-list");
  listEl.addEventListener("change", function (e) {
    var cb = e.target;
    if (!cb.classList || !cb.classList.contains("bsel")) return;
    if (cb.checked) sel[cb.value] = true; else delete sel[cb.value];
    var card = cb.closest(".batch-card");
    if (card) card.classList.toggle("is-picked", cb.checked);
    schedulePreview();
  });
  listEl.addEventListener("click", function (e) {
    var b = e.target.closest && e.target.closest("[data-del-batch]");
    if (b) { runDeleteFlow([b.getAttribute("data-del-batch")]); return; }
    var l = e.target.closest && e.target.closest("[data-del-layer]");
    if (l) deleteLayer(l.getAttribute("data-del-layer"), l.getAttribute("data-layer-name"));
  });

  // Load-time preview of every listed batch: decides which rows
  // are greyed (blockers non-empty) before anything is ticked.
  function refreshBlocked() {
    if (!isAdmin) return Promise.resolve();
    var rels = batches.map(function (b) { return b.rel; });
    if (!rels.length) return Promise.resolve();
    return C.api("/api/space/delete-preview", { batches: rels }).then(function (p) {
      blockedOf = {};
      (p.batches || []).forEach(function (row) { noteBlocked(row); });
      renderBatches();
      schedulePreview(true);
    }).catch(function () { /* rows stay selectable; the real delete still judges */ });
  }
  // `blockers` is the source of truth; the legacy single-string
  // `blocker` is only a fallback for a row that carries no list.
  function rowBlockers(row) {
    if (row.blockers && row.blockers.length) return row.blockers;
    if (row.blocker) return [{ code: "delete_blocked", text: row.blocker }];
    return [];
  }
  function noteBlocked(row) {
    var list = rowBlockers(row);
    if (list.length) blockedOf[row.rel] = list; else delete blockedOf[row.rel];
    return list.length > 0;
  }

  // ---------- selection preview + floating bar ----------
  function selected() {
    return batches.map(function (b) { return b.rel; }).filter(function (r) { return sel[r]; });
  }
  var previewTimer = null;
  function schedulePreview(now) {
    clearTimeout(previewTimer);
    preview = null;
    previewKey = "";
    renderBar();
    previewTimer = setTimeout(function () { previewSelection(); }, now ? 0 : 180);
  }
  // Resolves with the preview of the current selection (or null
  // when nothing is selected). Rows that turned blocked since they
  // were ticked are unticked, greyed and named in a notice.
  function previewSelection() {
    var rels = selected();
    if (!rels.length) { preview = null; previewKey = ""; renderBar(); return Promise.resolve(null); }
    var key = rels.join("\n");
    var seq = ++previewSeq;
    return C.api("/api/space/delete-preview", { batches: rels }).then(function (p) {
      if (seq !== previewSeq) return null;
      var dropped = [];
      (p.batches || []).forEach(function (row) {
        if (noteBlocked(row) && sel[row.rel]) { delete sel[row.rel]; dropped.push(row); }
      });
      if (dropped.length) {
        renderBatches();
        showNotice(dropped);
        return previewSelection();
      }
      preview = p;
      previewKey = key;
      renderBar();
      return p;
    }).catch(function (e) {
      if (seq !== previewSeq) return null;
      preview = null;
      renderBar("读取清理预览失败：" + e.message);
      return null;
    });
  }
  function showNotice(rows) {
    setOutcome(C.outcomeCard({
      kind: "notice",
      title: "以下 " + rows.length + " 项刚刚变为不可删除，已从所选中去掉",
      bodyHtml: '<ul class="outcome-rows">' + rows.map(function (r) {
        return '<li><span class="o-name">' + esc(r.name || baseName(r.rel)) + '</span><span class="o-why">' +
          rowBlockers(r).map(function (b) { return esc(b.text); }).join("；") + "</span></li>";
      }).join("") + "</ul>"
    }));
  }
  var barEl = document.getElementById("cleanup-bar");
  var sumEl = document.getElementById("cleanup-sum");
  var goBtn = document.getElementById("btn-cleanup-go");
  function renderBar(errText) {
    var rels = selected();
    barEl.hidden = !rels.length;
    if (!rels.length) return;
    var ready = preview && previewKey === rels.join("\n");
    if (!ready) {
      sumEl.innerHTML = '<b>已选 ' + rels.length + " 个批次</b>" +
        '<span class="muted">' + esc(errText || "正在计算可释放的空间…") + "</span>";
      // S-2: aria-disabled + reason tip instead of the disabled
      // attribute (a disabled button cannot show its tooltip).
      goBtn.setAttribute("aria-disabled", "true");
      goBtn.setAttribute("data-tip", errText ? "删除预览失败，稍后再试" : "正在计算可释放的空间…");
      return;
    }
    var p = preview;
    sumEl.innerHTML = '<b>已选 ' + rels.length + ' 个批次 · 合计 <span class="num" data-field="total_bytes" data-bytes="' + p.total_bytes + '">' + fmtGB(p.total_bytes) + " GB</span></b>" +
      '<span class="muted readout">当前已用 <span class="num" data-field="used_bytes" data-bytes="' + p.used_bytes + '">' + fmtGB(p.used_bytes) + " GB</span>" +
      ' → 删除后已用 <span class="num" data-field="used_after_bytes" data-bytes="' + p.used_after_bytes + '">' + fmtGB(p.used_after_bytes) + " GB</span>" +
      " · " + (p.quota_set
        ? '上限 <span class="num" data-field="quota_bytes" data-bytes="' + p.quota_bytes + '">' + fmtGB(p.quota_bytes) + " GB</span>"
        : '<span data-field="quota_bytes" data-bytes="">未设上限</span>') + "</span>";
    goBtn.removeAttribute("aria-disabled");
    goBtn.removeAttribute("data-tip");
  }
  document.getElementById("btn-cleanup-clear").addEventListener("click", function () {
    sel = {};
    renderBatches();
    schedulePreview(true);
  });
  goBtn.addEventListener("click", function () {
    if (goBtn.getAttribute("aria-disabled") === "true") return;
    runDeleteFlow(selected());
  });

  // ---------- delete flow (preview → confirm → delete) ----------
  // Always previews the exact set first: the confirm dialog lists
  // what the server says is deletable right now and its total.
  // One flow at a time. The bar button is NOT disabled meanwhile:
  // the confirm dialog hands focus back to it on cancel (§0.3).
  var flowBusy = false;
  function runDeleteFlow(rels) {
    if (!rels.length || flowBusy) return;
    flowBusy = true;
    goBtn.setAttribute("aria-busy", "true");
    return runFlow(rels).then(function () {
      flowBusy = false;
      goBtn.removeAttribute("aria-busy");
    });
  }
  function runFlow(rels) {
    return C.api("/api/space/delete-preview", { batches: rels }).then(function (p) {
      var ok = [], blocked = [];
      (p.batches || []).forEach(function (row) {
        if (noteBlocked(row)) { blocked.push(row); delete sel[row.rel]; } else ok.push(row);
      });
      if (blocked.length) { renderBatches(); showNotice(blocked); }
      if (!ok.length) { schedulePreview(true); return; }
      if (blocked.length) return runFlow(ok.map(function (r) { return r.rel; }));
      return confirmAndDelete(p, ok);
    }).catch(function (e) {
      setOutcome(errorCard("读取清理预览失败", e.message));
      renderBar();
    });
  }
  function confirmAndDelete(p, rows) {
    var single = rows.length === 1;
    var name = single ? (rows[0].name || baseName(rows[0].rel)) : "删除";
    var days = rows[0].trash_retention_days;
    var sealedN = rows.reduce(function (a, r) { return a + (r.sealed_layers || 0); }, 0) > 0;
    var restore = rows.filter(function (r) { return r.sealed_layers > 0 && r.restore_note; }).map(function (r) { return r.restore_note; })[0] ||
      rows[0].restore_note || "";
    var list = '<ul class="del-list">' + rows.map(function (r) {
      return "<li><span class=\"d-name\">" + esc(r.name || baseName(r.rel)) + '</span><span class="muted">' + esc(r.rel) + "</span>" +
        '<span class="num">' + C.fmtSize(r.size_bytes) + "</span>" +
        (r.sealed_layers ? '<span class="cap" data-tone="sealed">' + ICON.lock + "含 " + r.sealed_layers + " 个已封版类型层</span>" : "") + "</li>";
    }).join("") + "</ul>";
    return C.confirm({
      title: single ? "删除批次「" + name + "」？" : "删除所选的 " + rows.length + " 个批次？",
      level: 3,
      bodyHtml: list,
      cons: [
        // C6 copy, verbatim (§5.2); X = total_bytes.
        "删除后可释放上限额度 " + fmtGB(p.total_bytes) + " GB；磁盘空间要清空回收区后才释放",
        "JFrog 上已上传的内容不受影响",
        (days ? "回收区保留 " + days + " 天，期间可以恢复。" : "删除后先进回收区，期间可以恢复。") +
          (sealedN && restore ? restore + "。" : "")
      ],
      confirmText: single ? "删除批次" : "删除 " + rows.length + " 个批次",
      danger: true,
      requireText: name
    }).then(function (ok) {
      if (!ok) { renderBar(); return; }
      var relsNow = rows.map(function (r) { return r.rel; });
      return C.api("/api/space/delete-batches", { batches: relsNow, confirm: name }).then(function (resp) {
        relsNow.forEach(function (r) { delete sel[r]; });
        setOutcome(resultsCard(resp.results || {}, relsNow));
        C.toast("删除已完成，逐项结果见「批次」上方");
        load();
      }).catch(function (e) {
        var c = code(e);
        if (c === "batch_blocked") {
          setOutcome(batchBlockedCard((e.body && e.body.blocked) || [], relsNow));
          var first = document.querySelector("#delete-outcome [data-drop-blocked]") || document.querySelector("#delete-outcome [data-outcome-close]");
          if (first) first.focus();
          return;
        }
        if (isDeleteRefusal(e)) { setOutcome(errorCard("现在不能删除", e.message)); return; }
        if (c === "confirm_mismatch") { setOutcome(errorCard("确认文字不一致，未删除", e.message)); return; }
        setOutcome(errorCard("删除失败", e.message));
      }).then(function () { renderBar(); });
    });
  }

  // ---------- outcome panel ----------
  var outcomeEl = document.getElementById("delete-outcome");
  var pendingRetry = null;
  function setOutcome(html) { outcomeEl.innerHTML = html || ""; }
  outcomeEl.addEventListener("click", function (e) {
    if (e.target.closest("[data-outcome-close]")) { pendingRetry = null; setOutcome(""); return; }
    if (e.target.closest("[data-drop-blocked]") && pendingRetry) {
      var r = pendingRetry;
      pendingRetry = null;
      r.blocked.forEach(function (b) {
        delete sel[b.path];
        blockedOf[b.path] = [{ code: "delete_blocked", text: b.reason }];
      });
      r.rest.forEach(function (rel) { sel[rel] = true; });
      setOutcome("");
      renderBatches();
      // A NEW preview + typed confirm for the rest; the earlier
      // confirmation is never re-sent.
      runDeleteFlow(r.rest);
    }
  });
  function nameOf(rel) {
    for (var i = 0; i < batches.length; i++) if (batches[i].rel === rel) return batches[i].project + " / " + batches[i].batch;
    return rel;
  }
  function resultsCard(results, order) {
    var keys = order.filter(function (r) { return r in results; });
    Object.keys(results).forEach(function (r) { if (keys.indexOf(r) < 0) keys.push(r); });
    var anyFail = keys.some(function (r) { return results[r] !== "ok"; });
    return C.outcomeCard({
      kind: "results",
      tone: anyFail ? "pending" : "sealed",
      title: "删除结果",
      closeLabel: "关闭删除结果",
      bodyHtml: '<ul class="outcome-rows">' + keys.map(function (r) {
        var ok = results[r] === "ok";
        return '<li data-rel="' + esc(r) + '" data-ok="' + (ok ? "1" : "0") + '"><span class="o-name">' + esc(nameOf(r)) + "</span>" +
          (ok ? '<span class="cap" data-tone="sealed">' + ICON.ok + "已移入回收区</span>"
              : '<span class="cap" data-tone="danger">' + ICON.x + '未删除</span><span class="o-why">' + esc(results[r]) + "</span>") + "</li>";
      }).join("") + "</ul>"
    });
  }
  function batchBlockedCard(blocked, rels) {
    var bad = {};
    blocked.forEach(function (b) { bad[b.path] = true; });
    var rest = rels.filter(function (r) { return !bad[r]; });
    var n = blocked.length;
    if (rest.length) pendingRetry = { blocked: blocked, rest: rest };
    else {
      pendingRetry = null;
      blocked.forEach(function (b) { delete sel[b.path]; blockedOf[b.path] = [{ code: "delete_blocked", text: b.reason }]; });
      renderBatches();
    }
    return C.outcomeCard({
      kind: "batch_blocked",
      blocked: true,
      title: "以下 " + n + " 项刚刚变为不可删除，整批未删除",
      bodyHtml: '<ul class="outcome-rows">' + blocked.map(function (b) {
        return '<li data-rel="' + esc(b.path) + '"><span class="o-name">' + esc(nameOf(b.path)) + '</span><span class="o-why">' + esc(b.reason) + "</span></li>";
      }).join("") + "</ul>" +
      (rest.length
        ? '<div class="row row-wrap outcome-acts"><button type="button" class="btn btn-primary" data-drop-blocked>去掉这 ' + n + " 项后继续删除其余</button>" +
          '<span class="muted t13">其余 ' + rest.length + " 项会重新计算并再次确认，需要重新输入确认文字。</span></div>"
        : '<p class="muted t13">所选批次当前都不能删除，什么也没有删。</p>')
    });
  }
  function errorCard(title, text) {
    return C.outcomeCard({ kind: "error", blocked: true, title: title, bodyHtml: '<p class="o-why">' + esc(text) + "</p>" });
  }

  // ---------- single layer ----------
  function deleteLayer(rel, name) {
    // Preview first, on the same terms as the batch flow
    // (0.8.2 UI p3 integration): a blocked layer lists its
    // reasons and never reaches the confirmation dialog. If
    // the preview itself fails, fall through to the dialog —
    // the real delete still judges (the batch cards'
    // refreshBlocked uses the same fallback).
    C.api("/api/space/delete-preview", { batches: [rel] }).then(function (p) {
      var row = null;
      (p.batches || []).forEach(function (r) { if (r.rel === rel) row = r; });
      var list = row ? rowBlockers(row) : [];
      if (list.length) {
        setOutcome(C.outcomeCard({
          kind: "layer_blocked",
          blocked: true,
          title: "类型层「" + name + "」现在不能删除",
          bodyHtml: '<div class="blockers"><ul>' + list.map(function (b) {
            return '<li data-code="' + esc(b.code || "") + '">' + ICON.stop + "<span>" + esc(b.text) + "</span></li>";
          }).join("") + "</ul></div>"
        }));
        return;
      }
      confirmDeleteLayer(rel, name);
    }).catch(function () { confirmDeleteLayer(rel, name); });
  }
  function confirmDeleteLayer(rel, name) {
    C.confirm({
      title: "删除类型层「" + name + "」？",
      level: 3,
      cons: [
        "整层移入回收区（保留期过后物理删除）；恢复后类型层为未封版，封版记录保留在历史中。",
        "已封版的类型层也可以这样删：封版记录归档，JFrog 上已上传的内容不受影响。",
        "删除后可释放上限额度；磁盘空间要清空回收区后才释放。"
      ],
      confirmText: "删除本层",
      danger: true,
      requireText: name
    }).then(function (ok) {
      if (!ok) return;
      C.api("/api/space/delete-layer", { path: rel, confirm: name }).then(function () {
        var r = {}; r[rel] = "ok";
        setOutcome(resultsCard(r, [rel]));
        load();
      }).catch(function (e) {
        if (isDeleteRefusal(e)) {
          var r = {}; r[rel] = e.message;
          setOutcome(resultsCard(r, [rel]));
          return;
        }
        if (code(e) === "confirm_mismatch") { setOutcome(errorCard("确认文字不一致，未删除", e.message)); return; }
        setOutcome(errorCard("删除类型层失败", e.message));
      });
    });
  }

  // ---------- archives + trash ----------
  function renderArchives(archives) {
    trashKinds = {};
    archives.forEach(function (a) { trashKinds[a.trash_session] = a.kind; });
    var wrap = document.getElementById("archive-wrap");
    if (!archives.length) { wrap.hidden = true; return; }
    wrap.hidden = false;
    document.getElementById("archive-rows").innerHTML = archives.map(function (a) {
      return '<div class="frow"><span class="name"><span class="tile tile-sm" data-ft="folder">' + ICON.folder + "</span>" +
        "<span>" + esc(a.rel) + ' <span class="tag-big">' + (a.kind === "batch" ? "整批删除" : a.kind === "project" ? "整个项目删除" : "整层删除") + "</span></span></span>" +
        '<span class="size">' + C.fmtSize(a.size) + "</span>" +
        '<span class="time">' + esc(C.fmtTime(a.deleted_at)) + " · " +
        C.who(a.deleted_by && a.deleted_by.name, a.deleted_by && a.deleted_by.login, a.deleted_by && a.deleted_by.ip, "") + "</span>" +
        '<span class="ops">' + (isAdmin ? '<button type="button" class="btn btn-soft btn-sm" data-restore="' + esc(a.trash_session) + '" data-restore-rel="' + esc(a.rel) + '">恢复</button>' : '<span class="muted t12">仅系统管理员可恢复</span>') + "</span></div>";
    }).join("");
  }
  function renderTrash(items) {
    var rows = document.getElementById("trash-rows");
    document.getElementById("trash-note").textContent = items.length
      ? "共 " + items.length + " 项；回收区里的不计入用量，磁盘空间要清空回收区后才释放。「由某某替换」是上传替换下来的旧文件。"
      : "";
    if (!items.length) {
      rows.innerHTML = '<div class="empty"><div class="art" data-tone="idle">' + ICON.trash + '</div><h3>回收区是空的</h3><p>删除的文件、文件夹和被替换的旧文件会先到这里。</p></div>';
      return;
    }
    rows.innerHTML = items.map(function (it) {
      return '<div class="frow"><span class="name"><span class="tile tile-sm" data-ft="' + (it.is_dir ? "folder" : "other") + '">' + (it.is_dir ? ICON.folder : ICON.file) + "</span>" +
        "<span>" + esc(it.rel) +
        (it.note ? ' <span class="tag-big">' + esc(it.note) + "</span>" : "") +
        (it.deleted_by ? '<br><span class="sub">' + C.who(it.deleted_by, "", "", "") + "</span>" : "") +
        "</span></span>" +
        '<span class="size">' + C.fmtSize(it.size) + "</span>" +
        '<span class="time">' + esc(it.deleted_at || "") + "</span>" +
        '<span class="ops">' + (isAdmin ? '<button type="button" class="btn btn-soft btn-sm" data-restore="' + esc(it.session) + '" data-restore-rel="' + esc(it.rel) + '">恢复</button>' +
          // rc6 B2 (R6-6): free one item at once instead of waiting
          // for its retention to run out.
          ' <button type="button" class="btn btn-ghost btn-sm" data-release="' + esc(it.session) + '" data-release-rel="' + esc(it.rel) + '" data-release-size="' + (it.size || 0) + '">立即释放空间</button>'
          : '<span class="muted t12">仅系统管理员可恢复</span>') + "</span></div>";
    }).join("");
  }
  document.addEventListener("click", function (e) {
    var rb = e.target.closest && e.target.closest("[data-release]");
    if (!rb || !isAdmin) return;
    var session = rb.getAttribute("data-release");
    var rel = rb.getAttribute("data-release-rel") || "";
    var base = rel.split("/").pop();
    C.confirm({
      title: "立即释放「" + base + "」？",
      level: 3,
      cons: ["这一项会被物理删除，之后不能再恢复。", "释放 " + C.fmtSize(Number(rb.getAttribute("data-release-size")) || 0) + " 磁盘空间。", "只删本站回收区，JFrog 上的文件不受影响。"],
      confirmText: "立即释放",
      danger: true,
      requireText: base,
      returnFocus: rb
    }).then(function (ok) {
      if (!ok) return;
      rb.disabled = true;
      C.api("/api/trash/release", { session: session, confirm: base }).then(function () {
        C.toast("已释放：" + base);
        load();
      }).catch(function (err) {
        rb.disabled = false;
        C.toast("释放失败：" + err.message, { error: true });
      });
    });
  });
  document.addEventListener("click", function (e) {
    var btn = e.target.closest && e.target.closest("[data-restore]");
    if (!btn) return;
    var session = btn.getAttribute("data-restore");
    var rel = btn.getAttribute("data-restore-rel") || "";
    btn.disabled = true;
    C.api("/api/trash/restore", { session: session }).then(function (resp) {
      var kind = trashKinds[session];
      // §3.2 / restore_note: a restored batch / layer / project
      // comes back with its type layers UNSEALED; the seal
      // records stay in the history.
      var note = kind
        ? "已恢复「" + (resp.restored || rel) + "」：回到原位置，其下类型层为未封版（封版记录保留在历史中）。"
        : "已恢复「" + (resp.restored || rel) + "」：回到原位置。";
      setOutcome(C.outcomeCard({ kind: "restored", tone: "sealed", title: note }));
      C.toast(kind ? "已恢复（类型层为未封版）" : "已恢复");
      load();
    }).catch(function (err) {
      btn.disabled = false;
      // Restore refusals (same-name target, quota, disk) are shown
      // verbatim; the server text names the reason and the numbers.
      C.toast("恢复失败：" + err.message, { error: true });
    });
  });

  // 0.8.6 E: every action here (delete, restore, empty trash, new
  // limit) calls load(), which redrew this page's own numbers but
  // left the top-bar usage capsule at its page-load text. After the
  // first load, each load also takes the capsule from a fresh copy.
  var loadedOnce = false;
  function load() {
    if (loadedOnce) C.refreshChrome();
    loadedOnce = true;
    C.api("/api/space/status", {}).then(renderStatus).catch(function (e) {
      C.toast("读取空间状态失败：" + e.message, { error: true });
    });
    C.api("/api/trash/list", {}).then(function (resp) {
      renderTrash(resp.items || []);
    }).catch(function () {});
  }

  // ---------- admin: calibrate / empty trash / limit ----------
  if (isAdmin) {
    var cal = document.getElementById("btn-calibrate");
    if (cal) cal.addEventListener("click", function () {
      cal.disabled = true;
      C.api("/api/space/recalibrate", {}).then(function () {
        C.toast("校准完成");
        load();
      }).catch(function (e) { C.toast("校准失败：" + e.message, { error: true }); })
        .then(function () { cal.disabled = false; });
    });
    var empty = document.getElementById("btn-empty-trash");
    if (empty) empty.addEventListener("click", function () {
      C.confirm({
        title: "清空回收区？",
        level: 3,
        cons: ["回收区里的全部内容会被物理删除，无法恢复。", "清空后磁盘空间才真正释放（回收区本就不计入用量）。"],
        confirmText: "清空回收区",
        danger: true,
        requireText: "删除"
      }).then(function (ok) {
        if (!ok) return;
        C.api("/api/trash/empty", { confirm: "删除" }).then(function (resp) {
          C.toast("已清空回收区（" + (resp.emptied || 0) + " 项）" + (resp.busy ? "；" + resp.message : ""));
          load();
        }).catch(function (e) { C.toast("清空失败：" + e.message, { error: true }); });
      });
    });
    var save = document.getElementById("btn-limit-save");
    if (save) save.addEventListener("click", function () {
      var v = document.getElementById("limit-input").value.trim();
      var msg = document.getElementById("limit-msg");
      var gb = v === "" ? null : Number(v);
      if (v !== "" && !(gb > 0)) { msg.textContent = "上限要填正数（GB），或留空清除。"; return; }
      C.api("/api/space/limit", { limit_gb: gb }).then(function (resp) {
        msg.textContent = resp.below_usage
          ? "已保存。注意：新上限低于当前用量，新的上传会被拒绝，直到清理或调高上限。"
          : "已保存。";
        load();
      }).catch(function (e) { msg.textContent = "保存失败：" + e.message; });
    });
    var clear = document.getElementById("btn-limit-clear");
    if (clear) clear.addEventListener("click", function () {
      document.getElementById("limit-input").value = "";
      C.api("/api/space/limit", { limit_gb: null }).then(function () {
        document.getElementById("limit-msg").textContent = "上限已清除。";
        load();
      }).catch(function (e) {
        document.getElementById("limit-msg").textContent = "清除失败：" + e.message;
      });
    });
  }

  load();
})();
