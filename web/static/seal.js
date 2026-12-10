// seal.js — seal / unseal / verify / history on the type-layer
// publish page (contract §1.4), plus the legacy-release panel of
// the level-4 page. The whole-layer delete entry of the 「更多」
// menu moved to browse.js at 0.8.2 UI group 1 (R10: every level
// of browse.html shares the space page's preview-first flow).
//
// Seal and verify run as server tasks and are polled; while the
// seal runs the hero shows the P6 progress bar (indeterminate
// unless the task reports counts) and the primary button turns
// into a busy 「封版中…」. When the seal completes the page
// reloads with #upload, and jfrog.js opens the plan sheet by
// itself (principle 3: the next step comes to the user).
//
// Unseal uses the grade-3 typed-name confirm (§0.3, app.js) and
// is refused up front while a JFrog task runs on this layer.
// The 「解除 0.7.0 旧版封版（N 个）」 menu entry appears only
// when layer-status lists legacy seals (N = len(legacy_seals)).
// Errors branch on the envelope `code` (§0.2), never on text.
(function () {
  "use strict";
  var S = window.__VR_SEAL__ || {};
  var C = window.VRC || (window.VRC = {});
  var version = S.version || "";
  var dirName = S.name || "";
  var resultEl = document.getElementById("seal-result");

  // The layer state the server rendered into this page (0.8.6
  // pre-tag fix 1). Read once at load; jfrog.js' own polling state
  // and C.layerStatus move on, this does not.
  var initialLayerState = (window.__VR_JFROG__ && window.__VR_JFROG__.state) || "";
  // The 「封版状态异常」 banner is NOT driven by the layer state: a
  // layer that is "sealed" on record but whose content no longer
  // matches keeps state "sealed" and sets the separate stale flag
  // (template: {{else if .SealStale}}). Only the template knows it.
  var initialSealStale = !!(window.__VR_JFROG__ && window.__VR_JFROG__.sealStale === true);
  // Same story for the 「清单本体疑似被篡改」 banner (template:
  // {{if .SealTampered}}): driven by its own flag, not the layer
  // state. Supplement to the E1 rework — same defect class,
  // same reload rule, disclosed in the delivery.
  var initialSealTampered = !!(window.__VR_JFROG__ && window.__VR_JFROG__.sealTampered === true);

  function say(text, isError) { C.say(resultEl, text, isError); }
  function api(path, obj) { return C.api(path, obj); }
  function code(e) { return C.code(e); }
  function esc(s) { return C.esc(s); }

  // ---------- 0.8.6 B3: sidecar_warning on the seal result ----------
  // A finished seal task may carry `sidecar_warning` (server text,
  // shown exactly as received): the first upload of this layer
  // has to compute the missing check values first and will be
  // slow. It is a heads-up, not an error — a warm (amber) bar,
  // never red. The seal flow reloads the page right after the
  // result, so the text is kept in sessionStorage for the reloaded
  // page (shown once there, and again at the head of the JFrog
  // plan sheet through C.sidecarWarning).
  var SIDECAR_KEY = "vr-sidecar-warn:" + version;
  function showSidecarWarning(text) {
    if (!text || !resultEl) return;
    var old = document.getElementById("seal-sidecar-warn");
    if (old) old.remove();
    resultEl.insertAdjacentHTML("beforebegin", C.warmBarHTML(text, "seal-sidecar-warn"));
  }
  function noteSidecarWarning(text) {
    if (!text) return;
    showSidecarWarning(text);
    try { sessionStorage.setItem(SIDECAR_KEY, text); } catch (e) {}
  }
  try {
    var keptWarn = sessionStorage.getItem(SIDECAR_KEY);
    if (keptWarn) {
      sessionStorage.removeItem(SIDECAR_KEY);
      C.sidecarWarning = keptWarn;
      showSidecarWarning(keptWarn);
    }
  } catch (e) {}
  // K2 (group 1): dialogs opened from the 「更多」 menu return focus
  // to its button. `returnFocus` is the VR.confirm option of the
  // 公共部分变更请求 G1-6; until it lands, browse.js puts focus back
  // on #btn-more when a dialog closes with focus lost.
  var moreBtn = document.getElementById("btn-more");
  function fromMenu(opts) { if (moreBtn) opts.returnFocus = moreBtn; return opts; }

  // ---------- P6 seal progress ----------
  var progEl = document.getElementById("seal-progress");
  var progBar = document.getElementById("seal-progress-bar");
  var progText = document.getElementById("seal-progress-text");
  var progNum = document.getElementById("seal-progress-num");
  function showProgress(t) {
    if (!progEl) return;
    progEl.hidden = false;
    // P6 determinate progress (0.8.2 封版进度批，契约 §1.4):
    // the seal task object carries progress_done / progress_total
    // (files hashed / total files). The older field names stay as
    // fallbacks; without any counts the bar stays indeterminate.
    var done = t && (typeof t.progress_done === "number" ? t.progress_done
      : typeof t.done_files === "number" ? t.done_files : t.hashed_files);
    var total = t && (typeof t.progress_total === "number" ? t.progress_total
      : typeof t.total_files === "number" ? t.total_files : t.file_count);
    if (typeof done === "number" && typeof total === "number" && total > 0 && t.state === "running") {
      progBar.classList.remove("is-indeterminate");
      progBar.style.setProperty("--v", String(Math.min(1, done / total)));
      progBar.setAttribute("aria-valuenow", String(Math.round(done / total * 100)));
      progText.textContent = "计算校验值 " + done + " / " + total + " · 期间本层不能修改，页面可以照常浏览";
      if (progNum) progNum.textContent = Math.round(done / total * 100) + "%";
    }
  }
  function setPrimaryBusy(on) {
    var b = document.getElementById("btn-seal");
    if (!b) return;
    if (on) {
      b.disabled = true;
      b.setAttribute("aria-busy", "true");
      b.innerHTML = '<span class="busy-ring" aria-hidden="true"></span>封版中…';
    } else {
      b.disabled = false;
      b.removeAttribute("aria-busy");
      b.innerHTML = '<svg class="i" viewBox="0 0 24 24"><rect x="5" y="10.5" width="14" height="9.5" rx="2"/><path d="M8 10.5V8a4 4 0 0 1 8 0v2.5"/></svg>封版';
    }
  }

  function pollTask(id, done, onRunning) {
    api("/api/seal/status", { task_id: id }).then(function (t) {
      if (t.state === "running") {
        if (onRunning) onRunning(t);
        setTimeout(function () { pollTask(id, done, onRunning); }, 1000);
        return;
      }
      if (t.state === "failed") {
        if (progEl) progEl.hidden = true;
        setPrimaryBusy(false);
        say("封版/校验任务没有完成：" + (t.error || "未知错误"), true);
        return;
      }
      done(t);
    }).catch(function (err) {
      say("查询任务状态失败：" + err.message, true);
    });
  }

  // ---------- seal ----------
  var sealBtn = document.getElementById("btn-seal");
  if (sealBtn) {
    sealBtn.addEventListener("click", function () {
      C.confirm({
        title: "封版整个类型层「" + dirName + "」？",
        level: 2,
        cons: [
          "将全量计算本层全部版本文件夹的校验值，生成一份总清单并锁定本层",
          "封版后本层下禁止上传、覆盖和删除（解封后才可改动）",
          "类型层根目录下的散落文件也会进清单并冻结，但不会上传到 JFrog"
        ],
        confirmText: "封版"
      }).then(function (ok) {
        if (!ok) return;
        setPrimaryBusy(true);
        showProgress(null);
        say("");
        api("/api/seal", { path: version }).then(function (t) {
          pollTask(t.task_id, function (done) {
            var msg = "封版完成：" + done.file_count + " 个文件。";
            if (done.warnings && done.warnings.length) msg += "（只读设置警告 " + done.warnings.length + " 条）";
            say(msg + "马上打开上传面板…");
            noteSidecarWarning(done.sidecar_warning);
            // P-12 + G-6：toast 用契约口径「已封版：N 个版本
            // 文件夹 · M 个文件」（folder_count 由 seal 任务随
            // 完成结果下发，0.8.2 封版进度批）；任务未带
            // folder_count 时降级为只写文件数。
            var toastMsg = typeof done.folder_count === "number" && done.folder_count > 0
              ? "已封版：" + done.folder_count + " 个版本文件夹 · " + done.file_count + " 个文件"
              : "已封版：" + done.file_count + " 个文件";
            C.toast(toastMsg, { icon: "lock", tone: "sealed" });
            setTimeout(function () {
              window.location.hash = "upload";
              window.location.reload();
            }, 900);
          }, showProgress);
        }).catch(function (err) {
          if (progEl) progEl.hidden = true;
          setPrimaryBusy(false);
          say("封版失败：" + err.message, true);
        });
      });
    });
  }

  // ---------- verify (menu item + abnormal / 7C banner buttons) ----------
  // Removes the server-rendered 「封版状态异常」 / 「清单疑似被篡改」
  // banner in place once a FRESH layer-status answer shows the flag
  // gone (the initial values only tell whether the banner was ever on
  // this page). The template renders at most one of the two (tampered
  // wins). If the answer still carries a flag, or the state is not
  // sealed after a pass, the page and the server disagree in a way a
  // banner removal cannot fix: reload once. If the re-read itself
  // fails the banner stays and the user is told to refresh.
  function clearSealBanners() {
    api("/api/seal/layer-status", { path: version }).then(function (r) {
      var stale = r && r.manifest_stale === true;
      var tampered = r && r.manifest_tampered === true;
      if (!r || r.state !== "sealed" || stale || tampered) {
        say("校验通过：目录内容与封版清单完全一致。正在刷新页面…");
        window.location.reload();
        return;
      }
      ["banner-seal-tampered", "banner-seal-stale"].forEach(function (id) {
        var el = document.getElementById(id);
        if (el && el.parentNode) el.parentNode.removeChild(el);
      });
      // cards, hero numbers and step bar come from the same fresh state
      if (C.refreshLayerPage) C.refreshLayerPage();
    }).catch(function (err) {
      say("校验通过，但读取最新封版状态失败：" + err.message + "。请刷新页面。", true);
    });
  }
  var verifying = false;
  function runVerify() {
    if (verifying) { say("正在全量校验，请稍候"); return; }
    verifying = true;
    say("正在全量校验…（大版本全量计算需要一些时间）");
    api("/api/verify", { path: version }).then(function (t) {
      pollTask(t.task_id, function (done) {
        verifying = false;
        var d = done.diff || {};
        if (d.ok) {
          say("校验通过：目录内容与封版清单完全一致。");
          C.toast("校验通过");
          // 0.8.6 pre-tag fix 1 (reworked). A pass
          // can flip the layer back to normal, but the banner is
          // SERVER-RENDERED, so this script has to fix the page up
          // itself. The baseline for "was there a banner" is what the
          // server rendered into this page (initial*), never session
          // memory: C.layerStatus is overwritten by every background
          // poll. Three cases:
          //  - rendered with a layer state other than sealed (e.g.
          //    abnormal): the flip changes capsules, menu, step bar and
          //    more; clearing one banner is not enough, so the whole
          //    page is reloaded directly (no gate: the user asked).
          //  - rendered sealed WITH a stale / tampered banner: re-read
          //    the layer state and, only if THAT answer says the flag is
          //    gone, remove the banner node in place. No navigation.
          //  - rendered sealed and clean: quiet partial refresh only.
          if (initialLayerState !== "sealed") {
            say("校验通过：目录内容与封版清单完全一致。正在刷新页面…");
            window.location.reload();
          } else if (initialSealStale || initialSealTampered) {
            clearSealBanners();
          } else if (C.refreshLayerPage) {
            C.refreshLayerPage();
          }
          return;
        }
        var parts = [];
        if (d.manifest_tampered) parts.push("清单本体已被改动");
        if (d.manifest_missing) parts.push("清单文件缺失");
        if (d.missing && d.missing.length) parts.push("缺失 " + d.missing.length + " 个：" + d.missing.join("、"));
        if (d.extra && d.extra.length) parts.push("新增 " + d.extra.length + " 个：" + d.extra.join("、"));
        if (d.changed && d.changed.length) parts.push("内容被改 " + d.changed.length + " 个：" + d.changed.join("、"));
        say("校验发现差异 — " + parts.join("；") + "。页面将刷新以显示最新封版状态。", true);
        setTimeout(function () { window.location.reload(); }, 2500);
      });
    }).catch(function (err) {
      verifying = false;
      say("校验失败：" + err.message, true);
    });
  }
  document.querySelectorAll("[data-verify]").forEach(function (b) {
    b.addEventListener("click", runVerify);
  });

  // ---------- unseal (grade 3) ----------
  var unsealBtn = document.getElementById("btn-unseal");
  if (unsealBtn) {
    // P-11（设计一致性批）：上传进行中时，菜单项原位呈禁用态并写明
    // 原因（原来只有点下去才 toast 报错）。jfrog.js 用 body 的
    // data-jfrog-running 标记运行态，这里观察它同步。
    var unsealNote = null;
    function syncUnsealState() {
      var running = document.body.getAttribute("data-jfrog-running") === "1";
      if (running) {
        unsealBtn.setAttribute("aria-disabled", "true");
        if (!unsealNote) {
          unsealNote = document.createElement("small");
          unsealBtn.appendChild(unsealNote);
        }
        unsealNote.textContent = "上传进行中，结束后才能解封";
      } else {
        unsealBtn.removeAttribute("aria-disabled");
        if (unsealNote) { unsealNote.remove(); unsealNote = null; }
      }
    }
    syncUnsealState();
    new MutationObserver(syncUnsealState).observe(document.body, {
      attributes: true, attributeFilter: ["data-jfrog-running"]
    });
    var isAdmin = !!(window.__VR__ && window.__VR__.isAdmin) || !!(window.__VR_JFROG__ && window.__VR_JFROG__.admin);
    function listLayerFolders() {
      var names = [];
      if (C.layerStatus && Array.isArray(C.layerStatus.folders)) {
        C.layerStatus.folders.forEach(function (f) {
          if (f && f.name && names.indexOf(f.name) === -1) names.push(f.name);
        });
      }
      if (!names.length) {
        document.querySelectorAll(".vf-card[data-folder], .vf-card[data-name]").forEach(function (el) {
          var n = el.getAttribute("data-folder") || el.getAttribute("data-name");
          if (n && names.indexOf(n) === -1) names.push(n);
        });
      }
      return names;
    }
    unsealBtn.addEventListener("click", function () {
      if (document.body.getAttribute("data-jfrog-running") === "1") {
        C.toast("有上传任务进行中，结束后才能解封", { error: true });
        say("有上传任务进行中，结束后才能解封", true);
        return;
      }
      var folders = isAdmin ? listLayerFolders() : [];
      var modeBody = "";
      if (isAdmin) {
        var optsHtml = folders.length
          ? '<option value="">请选择要允许删除/修改的版本文件夹…</option>' + folders.map(function (n) {
            return '<option value="' + esc(n) + '">' + esc(n) + "</option>";
          }).join("")
          : '<option value="">当前层无可选择版本文件夹</option>';
        modeBody =
          '<div class="lf" style="margin-top:10px">' +
          '<label>解封模式</label>' +
          '<label class="row" style="gap:8px;align-items:flex-start"><input type="radio" name="vr-unseal-mode" value="append" checked><span><b>追加解封（默认）</b><br><span class="muted t12">仅允许上传新内容，已有已封版内容保持锁定；完成后请重新封版。</span></span></label>' +
          '<label class="row" style="gap:8px;align-items:flex-start;margin-top:6px"><input type="radio" name="vr-unseal-mode" value="delete"><span><b>删除解封（仅系统管理员）</b><br><span class="muted t12">仅放开选定的单个版本文件夹以供删除或修改，其余版本保持锁定；操作会记入审计日志。</span></span></label>' +
          '</div>' +
          '<div class="lf" id="vr-unseal-target-wrap" hidden style="margin-top:8px">' +
          '<label for="vr-unseal-target">目标版本文件夹（必填）</label>' +
          '<span class="field"><select id="vr-unseal-target" class="sans">' + optsHtml + "</select></span>" +
          "</div>";
      }
      C.confirm(fromMenu({
        title: "解封「" + dirName + "」？",
        level: 3,
        cons: isAdmin
          ? [
            "追加解封仅放开新内容上传；删除解封仅放开选定的目标版本文件夹",
            "本层将进入解封窗口并暂停上传 JFrog，完成后需要重新封版"
          ]
          : [
            "解封后进入追加窗口，仅允许上传新内容，已有已封版内容保持锁定",
            "本层将暂停上传 JFrog，完成后需要重新封版；如需删除已封版版本请联系系统管理员"
          ],
        bodyHtml: modeBody,
        confirmText: "解封",
        danger: true,
        requireText: dirName,
        onOpen: function (modal, okBtn) {
          if (!isAdmin) return;
          var typeInput = modal.querySelector("#vr-confirm-type");
          var radios = modal.querySelectorAll('input[name="vr-unseal-mode"]');
          var wrap = modal.querySelector("#vr-unseal-target-wrap");
          var sel = modal.querySelector("#vr-unseal-target");
          function currentMode() {
            var checked = modal.querySelector('input[name="vr-unseal-mode"]:checked');
            return checked ? checked.value : "append";
          }
          function syncOk() {
            var m = currentMode();
            if (wrap) wrap.hidden = m !== "delete";
            var textOk = !typeInput || typeInput.value === dirName;
            var targetOk = m !== "delete" || (sel && sel.value !== "");
            okBtn.disabled = !(textOk && targetOk);
          }
          radios.forEach(function (r) { r.addEventListener("change", syncOk); });
          if (sel) sel.addEventListener("change", syncOk);
          if (typeInput) typeInput.addEventListener("input", syncOk);
          syncOk();
        },
        onConfirm: function (modal) {
          if (!isAdmin) return { mode: "append", target: "" };
          var checked = modal.querySelector('input[name="vr-unseal-mode"]:checked');
          var m = checked ? checked.value : "append";
          var sel = modal.querySelector("#vr-unseal-target");
          var target = sel ? sel.value : "";
          if (m === "delete" && !target) return false;
          return { mode: m, target: m === "delete" ? target : "" };
        }
      })).then(function (res) {
        if (!res) return;
        var payload = res.mode === "delete"
          ? { path: version, confirm_name: dirName, mode: "delete", target: res.target }
          : { path: version, confirm_name: dirName, mode: "append" };
        api("/api/unseal", payload).then(function () {
          say(res.mode === "delete" ? "已开启删除解封窗口（目标：" + res.target + "），页面即将刷新。" : "已开启追加解封窗口，页面即将刷新。");
          setTimeout(function () { window.location.reload(); }, 800);
        }).catch(function (err) {
          // confirm_mismatch carries the server's exact wording
          // (§0.3); every other code shows its own message too.
          say((code(err) === "confirm_mismatch" ? "" : "解封失败：") + err.message, true);
        });
      });
    });
  }

  // ---------- delete this layer: see browse.js (R10, group 1) ----------
  // 「更多 → 删除本层」 now previews first (POST /api/space/delete-preview),
  // lists blockers without opening the dialog, branches refusals on
  // code and shows a per-item result card — the same flow as the
  // project / batch / type-layer cards of the browse levels.

  // ---------- history (menu) ----------
    // ---------- clear abnormal (admin only, rc5 P1c) ----------
  document.querySelectorAll("[data-clear-abnormal]").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var opts = {
        title: "清除「" + dirName + "」的需要处理状态？",
        level: 3,
        cons: [
          "仅在系统管理员已核查磁盘文件与封版清单差异原因后使用",
          "清除后本层恢复为未封版状态，需重新封版后才能上传 JFrog；原因将记入审计日志"
        ],
        bodyHtml:
          '<div class="lf" style="margin-top:10px">' +
          '<label for="vr-clear-reason">核查结论与清除原因（必填）</label>' +
          '<span class="field"><textarea id="vr-clear-reason" class="sans" rows="2" placeholder="请说明已核查的情况及清除原因（将写入审计日志）"></textarea></span>' +
          "</div>",
        confirmText: "清除需要处理",
        danger: true,
        requireText: dirName,
        onOpen: function (modal, okBtn) {
          var typeInput = modal.querySelector("#vr-confirm-type");
          var reasonInput = modal.querySelector("#vr-clear-reason");
          function syncOk() {
            var textOk = !typeInput || typeInput.value === dirName;
            var reasonOk = reasonInput && reasonInput.value.trim().length > 0;
            okBtn.disabled = !(textOk && reasonOk);
          }
          if (typeInput) typeInput.addEventListener("input", syncOk);
          if (reasonInput) reasonInput.addEventListener("input", syncOk);
          syncOk();
        },
        onConfirm: function (modal) {
          var reasonInput = modal.querySelector("#vr-clear-reason");
          var reason = reasonInput ? reasonInput.value.trim() : "";
          if (!reason) return false;
          return { reason: reason };
        }
      };
      C.confirm(btn.closest && btn.closest(".menu") ? fromMenu(opts) : opts).then(function (res) {
        if (!res || !res.reason) return;
        api("/api/seal/clear-abnormal", { path: version, confirm_name: dirName, reason: res.reason }).then(function () {
          say("已清除需要处理状态并恢复为未封版，页面即将刷新。");
          setTimeout(function () { window.location.reload(); }, 800);
        }).catch(function (err) {
          say((code(err) === "confirm_mismatch" ? "" : "清除需要处理失败：") + err.message, true);
        });
      });
    });
  });

  var ACTION_TEXT = { seal: "封版", unseal: "解封", clear_abnormal: "清除需要处理", legacy_release: "解除旧版封版", legacy_release_all: "解除全部旧版封版" };
  var historyBtn = document.getElementById("btn-history");
  if (historyBtn) {
    historyBtn.addEventListener("click", function () {
      api("/api/seal/history", { path: version }).then(function (res) {
        var list = (res.history || []).slice().reverse();
        var body = list.length
          ? '<div class="hist">' + list.map(function (h) {
            var facts = [];
            if (typeof h.folder_count === "number") facts.push(h.folder_count + " 个版本文件夹");
            if (typeof h.file_count === "number") facts.push(h.file_count + " 个文件");
            if (h.folder) facts.push("文件夹 " + esc(h.folder));
            if (h.manifest_sha256) facts.push('清单指纹 <span class="mono">' + esc(h.manifest_sha256.slice(0, 8)) + "…</span>");
            return '<div class="it"><span class="dot" data-tone="' + (h.action === "seal" ? "sealed" : h.action === "unseal" ? "pending" : "legacy") + '"></span>' +
              "<div><b>" + esc(ACTION_TEXT[h.action] || h.action) + "</b> · " +
              C.who(h.name || h.user, h.user, h.ip, C.fmtTime(h.at)) +
              (facts.length ? '<div class="muted t12">' + facts.join(" · ") + "</div>" : "") + "</div>" +
              '<span class="muted t12 num">' + esc(C.fmtTime(h.at)) + "</span></div>";
          }).join("") + "</div>"
          : '<p class="muted">本层还没有封版记录。</p>';
        C.confirm(fromMenu({ title: "历史封版记录", bodyHtml: body, noCancel: true, confirmText: "关闭" }));
      }).catch(function (err) { say("读取历史封版记录失败：" + err.message, true); });
    });
  }

  // ---------- legacy seals (layer page: from layer-status) ----------
  var legacyAllBtn = document.getElementById("btn-legacy-all");
  var legacyN = 0;
  // B-1 (0.8.2 backend walkthrough): a page that LANDS mid-seal
  // used to render the determinate bar once from the layer-status
  // snapshot and then freeze — layer-status is fetched once at
  // page load. The status now also carries the running task's id
  // (§1.1): join the same seal/status poll loop the initiator
  // runs, so the bar keeps advancing; on completion mirror the
  // initiator's toast + reload into the sealed state — but NOT
  // its #upload reload (N-3): the bystander did not start this
  // seal, so their page must not be dragged into the JFrog plan
  // sheet (which would also fire a remote precheck). Joined at
  // most once per page; the failed branch is pollTask's own.
  var landingJoined = false;
  function joinLandingPoll(taskId) {
    if (landingJoined || !taskId) return;
    landingJoined = true;
    setPrimaryBusy(true);
    pollTask(taskId, function (done) {
      var toastMsg = typeof done.folder_count === "number" && done.folder_count > 0
        ? "已封版：" + done.folder_count + " 个版本文件夹 · " + done.file_count + " 个文件"
        : "已封版：" + done.file_count + " 个文件";
      C.toast(toastMsg, { icon: "lock", tone: "sealed" });
      noteSidecarWarning(done.sidecar_warning);
      // This page did not start the seal, so the reload is automatic:
      // through the gate (app.js C.autoReload) — held back while the
      // visitor is typing / has a dialog or drawer open / has boxes
      // ticked, and carried out by the publish page's beat after.
      C.autoReload("seal-landing", null, 900);
    }, showProgress);
  }

  function applyLayerStatus(st) {
    if (!st) return;
    // P6: a page that lands while the layer is sealing gets the
    // running task's counts on layer-status (§1.1) — feed the
    // same determinate progress bar the seal poller drives.
    if (st.state === "sealing" && typeof st.progress_total === "number") {
      showProgress({ state: "running", progress_done: st.progress_done, progress_total: st.progress_total });
      joinLandingPoll(st.task_id);
    }
    legacyN = (st.legacy_seals || []).length;
    if (legacyAllBtn) {
      legacyAllBtn.hidden = legacyN === 0;
      var t = document.getElementById("legacy-all-text");
      if (t) t.textContent = "解除 0.7.0 旧版封版（" + legacyN + " 个）";
    }
    var banner = document.getElementById("banner-legacy");
    if (banner) {
      banner.hidden = legacyN === 0;
      var c = document.getElementById("legacy-count");
      if (c) c.textContent = String(legacyN);
    }
  }
  document.addEventListener("vr:layer-status", function (e) { applyLayerStatus(e.detail); });
  if (C.layerStatus) applyLayerStatus(C.layerStatus);
  if (legacyAllBtn) {
    legacyAllBtn.addEventListener("click", function () {
      if (!legacyN) return;
      C.confirm(fromMenu({
        title: "解除本层 " + legacyN + " 个旧版封版？",
        level: 2,
        cons: ["将解除本类型层下全部旧版封版（0.7.0 遗留），旧清单会归档移走。"],
        confirmText: "全部解除",
        danger: true
      })).then(function (ok) {
        if (!ok) return;
        api("/api/seal/release-legacy-all", { path: version }).then(function (res) {
          var msg = "已解除 " + (res.released || []).length + " 个旧封版。";
          if (res.failed && res.failed.length) msg += "失败：" + res.failed.join("；");
          say(msg, !!(res.failed && res.failed.length));
          setTimeout(function () { window.location.reload(); }, 1200);
        }).catch(function (err) { say("解除失败：" + err.message, true); });
      });
    });
  }

  // ---------- level-4 page: legacy release (one) ----------
  var legacyOneBtn = document.getElementById("btn-legacy-one");
  if (legacyOneBtn) {
    legacyOneBtn.addEventListener("click", function () {
      C.confirm({
        title: "解除本版本旧版封版？",
        level: 2,
        cons: ["将解除本版本的旧版封版（0.7.0 遗留），旧清单会归档移走。"],
        confirmText: "解除",
        danger: true
      }).then(function (ok) {
        if (!ok) return;
        api("/api/seal/release-legacy", { path: version }).then(function () {
          say("旧封版已解除，页面即将刷新。");
          setTimeout(function () { window.location.reload(); }, 800);
        }).catch(function (err) { say("解除失败：" + err.message, true); });
      });
    });
  }

  // ---------- level-4 page: delete version — REMOVED (0.8.2 UI p2) ----------
  // Contract appendix C item 3: the
  // version-folder page keeps no 「删除本版本」 button; deleting a
  // version folder is a row action of the parent listing. The
  // §2.3 token protocol (delete/prepare → delete) is unchanged
  // server-side; this page no longer drives it.
})();
