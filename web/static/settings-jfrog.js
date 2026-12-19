
// DEPRECATED (Redesign v2): /settings/jfrog now loads /static/dist/settings-jfrog.js
// (built from web/src/settings-jfrog/main.tsx). This legacy file stays on disk only
// for pre-redesign static source references.
//
// settings-jfrog.js — JFrog 仓库路径 settings page (contract §6;
// M5 UI over the targets APIs, aligned to prototype v2 at 0.8.2
// UI group 2).
//
// Preview goes through the server-side Expand
// (POST /api/jfrog/targets/preview) — the same code path as the
// web Start flow and the backup-script endpoint, so no rule drift.
// The page keeps NO copy of the template rules: whether a
// template is legal is the server's 400 and its wording, shown
// verbatim (§6.1 「非法模板 → 400，文案原样展示」).
//
// G2 floating bar (§6.3, the space page's .actionbar pattern):
//   - appears only while the three template fields differ from
//     the saved values (prototype v2); its line says how many
//     fields changed; each changed field carries 「未保存」;
//   - 「放弃修改」 restores the saved values; 「保存」 posts the three
//     fields plus the loaded revision to /api/jfrog/targets/set
//     and is disabled while the server says the current input is
//     illegal, or while a save is in flight;
//   - previews run by themselves 450 ms after typing stops (and
//     on 「预览展开结果」), newest answer wins;
//   - a revision conflict (409) is reported as such and NEVER
//     overwrites: the 「当前生效值」 block is refreshed from
//     /api/jfrog/targets/get with the other writer's values, the
//     user's input stays in the fields, and only a second explicit
//     「保存」 replaces the other writer's values.
// Version admins get the read-only view: no inputs, no buttons.
(function () {
  "use strict";
  var S = window.__VR_SETTINGS__ || {};
  var C = window.VRC || (window.VRC = {});
  var revision = S.revision || 0;

  var inDefault = document.getElementById("in-default");
  var inFormal = document.getElementById("in-formal");
  var inFunc = document.getElementById("in-func");
  var inBatch = document.getElementById("in-batch");
  var previewBox = document.getElementById("preview-box");
  var resultEl = document.getElementById("settings-result");
  var bar = document.getElementById("set-bar");
  var barTxt = document.getElementById("set-bar-txt");
  var saveBtn = document.getElementById("btn-save");
  var discardBtn = document.getElementById("btn-discard");
  var previewBtn = document.getElementById("btn-preview");

  // #19 (0.8.3 第三批): the read-only banner names the system
  // administrators by DISPLAY NAME only — no login, no IP. The
  // names come from __VR_SETTINGS__.adminNames (an array of display
  // name strings, server-filled); without it the sentence stands
  // as 「……请联系系统管理员。」.
  var roAdmin = document.getElementById("set-ro-admin");
  var adminNames = (S.adminNames || []).filter(function (n) { return typeof n === "string" && n.trim(); });
  if (roAdmin && adminNames.length) roAdmin.textContent = " " + adminNames.join("、");

  // F1: version admins get the read-only view —
  // no inputs, no buttons, nothing to wire.
  if (!inDefault || !inFormal || !inFunc || !saveBtn) return;

  function say(text, isError) { C.say(resultEl, text, isError); }
  var FIELDS = [
    { el: inDefault, key: "default", label: "默认路径" },
    { el: inFormal, key: "formal_override", label: "正式版本单独设置" },
    { el: inFunc, key: "func_override", label: "功能版本单独设置" }
  ];
  // The saved values (server-rendered data-saved; replaced by every
  // successful save and by a conflict refresh).
  var saved = {};
  FIELDS.forEach(function (f) { saved[f.key] = f.el.getAttribute("data-saved") || ""; });
  function fields() {
    return { "default": inDefault.value, formal_override: inFormal.value, func_override: inFunc.value };
  }

  // ---------- dirty state + floating bar ----------
  var invalidMsg = "";   // server's 400 text for the current input ("" = fine / unknown)
  var saving = false;
  var conflictNote = false;
  function changed() { return FIELDS.filter(function (f) { return f.el.value !== saved[f.key]; }); }
  function update() {
    var ch = changed();
    FIELDS.forEach(function (f) {
      var mark = document.querySelector('[data-unsaved-for="' + f.el.id + '"]');
      if (mark) mark.hidden = f.el.value === saved[f.key];
    });
    // T-3: the advanced section's summary line tracks whether any
    // override is currently filled in.
    var advState = document.getElementById("adv-state");
    if (advState) advState.textContent = (inFormal.value || inFunc.value) ? "已启用" : "未启用";
    var wasHidden = bar.hidden;
    bar.hidden = !ch.length && !saving;
    if (!bar.hidden) {
      if (invalidMsg) {
        barTxt.innerHTML = '<b class="set-bar-why">路径有误，修正后才能保存</b><span class="muted">：' + C.esc(invalidMsg) + "</span>";
      } else {
        var one = ch.length === 1 ? ch[0] : null;
        barTxt.innerHTML = "<b>有 " + ch.length + " 处未保存的修改</b>" +
          (one ? '<span class="muted">：' + C.esc(one.label) + " " + C.esc(saved[one.key] || "（空）") +
            ' → <span class="mono">' + C.esc(one.el.value || "（空）") + "</span></span>" : "") +
          (conflictNote ? '<span class="muted">（对方的修改已在上面「当前生效值」里，再点「保存」才会覆盖）</span>' : "");
      }
    }
    saveBtn.disabled = !!invalidMsg || saving || !ch.length;
    discardBtn.disabled = saving;
    if (wasHidden !== bar.hidden && bar.hidden && bar.contains(document.activeElement)) inDefault.focus();
  }

  // ---------- preview (server-side expand) ----------
  function highlight(tpl) {
    // Render the template with its variables marked, plus the
    // auto-appended folder name segment.
    var out = C.esc(tpl)
      .replace(/\{批次\}/g, "<mark>{批次}</mark>")
      .replace(/\{类型\}/g, "<mark>{类型}</mark>");
    return out + '<span class="auto">&lt;版本文件夹名&gt;</span>';
  }
  // #19: the expanded sample path right under each input (same
  // server answer as the 「预览」 block; nothing expanded here).
  // Default field: one line per version type that follows it; an
  // override field: its own type's line, or — when left empty —
  // the default path it falls back to.
  var pvIn = {
    "default": document.getElementById("pv-in-default"),
    formal: document.getElementById("pv-in-formal"),
    func: document.getElementById("pv-in-func")
  };
  function pvLine(label, path) {
    return "<span>" + C.icon("open", "i-sm") + '<span class="grow">' + C.esc(label) + ' <span class="mono">' + C.esc(path) + "</span></span></span>";
  }
  function showInline(p) {
    var f = p && p.formal, g = p && p.func;
    var formalOwn = !!inFormal.value.trim(), funcOwn = !!inFunc.value.trim();
    if (pvIn["default"]) {
      var lines = [];
      if (f && !formalOwn) lines.push(pvLine("正式版本 →", f.sample_path));
      if (g && !funcOwn) lines.push(pvLine("功能版本 →", g.sample_path));
      pvIn["default"].innerHTML = lines.length ? lines.join("")
        : (f || g ? '<span class="muted">两种版本都已单独设置，默认路径当前不生效</span>' : "");
    }
    if (pvIn.formal) pvIn.formal.innerHTML = f ? pvLine(formalOwn ? "→" : "留空，用默认路径 →", f.sample_path) : "";
    if (pvIn.func) pvIn.func.innerHTML = g ? pvLine(funcOwn ? "→" : "留空，用默认路径 →", g.sample_path) : "";
  }
  var pvSeq = 0, pvTimer = null;
  function preview(manual) {
    clearTimeout(pvTimer);
    var mine = ++pvSeq;
    var body = fields();
    body.batch = inBatch.value;
    if (manual) say("预览中…", false);
    return C.api("/api/jfrog/targets/preview", body).then(function (p) {
      if (mine !== pvSeq) return;
      var html = "";
      [["formal", "正式版本"], ["func", "功能版本"]].forEach(function (pair) {
        var one = p[pair[0]];
        if (!one) return;
        html += '<div class="preview-row"><span class="muted t13">' + pair[1] + " · 模板</span>" +
          '<span class="arrow-path"><span class="mono">' + highlight(one.template) + "</span></span></div>" +
          '<div class="preview-row"><span class="muted t13">' + pair[1] + " · 样例</span>" +
          '<span class="arrow-path">' + C.icon("open", "i-sm") + '<span class="mono">' +
          C.esc(one.sample_path) + "</span></span></div>";
      });
      previewBox.innerHTML = html;
      showInline(p);
      invalidMsg = "";
      markInvalid(false);
      say("", false);
      update();
    }, function (err) {
      if (mine !== pvSeq) return;
      previewBox.innerHTML = "";
      showInline(null);
      // 400 = the template itself is illegal: the server's text,
      // verbatim, and 「保存」 waits until it is fixed. Anything
      // else (network, 5xx) says so but does not block saving —
      // the save request is judged on its own.
      if (err.status === 400 || C.code(err) === "bad_request") {
        invalidMsg = err.message;
        markInvalid(true);
        say(err.message, true);
      } else {
        invalidMsg = "";
        markInvalid(false);
        say("预览失败：" + err.message, true);
      }
      update();
    });
  }
  function markInvalid(on) {
    // The server names the problem in its text; every changed field
    // is marked so the eye lands on what was edited.
    FIELDS.forEach(function (f) {
      var field = f.el.parentNode;
      field.classList.toggle("is-invalid", on && (f.el.value !== saved[f.key] || !changed().length));
      f.el.setAttribute("aria-invalid", on && field.classList.contains("is-invalid") ? "true" : "false");
      if (on) f.el.setAttribute("aria-errormessage", "settings-result"); else f.el.removeAttribute("aria-errormessage");
    });
  }
  function schedulePreview() {
    clearTimeout(pvTimer);
    pvTimer = setTimeout(function () { preview(false); }, 450);
  }
  FIELDS.forEach(function (f) {
    f.el.addEventListener("input", function () { conflictNote = false; update(); schedulePreview(); });
  });
  inBatch.addEventListener("input", schedulePreview);
  previewBtn.addEventListener("click", function () { preview(true); });

  // Variable pills insert at the caret of their field, without
  // stealing it first (mousedown keeps the selection).
  document.querySelectorAll("[data-insert]").forEach(function (pill) {
    pill.addEventListener("mousedown", function (e) { e.preventDefault(); });
    pill.addEventListener("click", function () {
      var input = document.getElementById(pill.getAttribute("data-for"));
      if (!input) return;
      var text = pill.getAttribute("data-insert");
      var start = input.selectionStart != null ? input.selectionStart : input.value.length;
      var end = input.selectionEnd != null ? input.selectionEnd : input.value.length;
      input.value = input.value.slice(0, start) + text + input.value.slice(end);
      input.focus();
      input.setSelectionRange(start + text.length, start + text.length);
      input.dispatchEvent(new Event("input"));
    });
  });

  // ---------- current values block ----------
  function showCurrent(v) {
    document.getElementById("cur-default").textContent = v["default"];
    document.getElementById("cur-formal").textContent = v.formal_override || "（空，用默认）";
    document.getElementById("cur-func").textContent = v.func_override || "（空，用默认）";
    var at = v.updated_at ? (C.fmtTime(v.updated_at) || v.updated_at) : "";
    document.getElementById("cur-updated").textContent =
      (v.updated_by || "") + (at ? " · " + at : "") + (v.updated_via ? " · 来源 " + v.updated_via : "");
  }
  function adopt(v) {
    if (typeof v.revision === "number") revision = v.revision;
    saved = { "default": v["default"] || "", formal_override: v.formal_override || "", func_override: v.func_override || "" };
    showCurrent(v);
  }

  // ---------- discard / save ----------
  discardBtn.addEventListener("click", function () {
    FIELDS.forEach(function (f) { f.el.value = saved[f.key]; });
    conflictNote = false;
    update();
    preview(false);
    inDefault.focus();
    C.toast("已放弃修改");
  });
  function isConflict(err) { return err.status === 409 || C.code(err) === "conflict"; }
  saveBtn.addEventListener("click", function () {
    if (saveBtn.disabled) return;
    var body = fields();
    body.revision = revision;
    saving = true;
    update();
    say("", false);
    C.busy(saveBtn, C.api("/api/jfrog/targets/set", body), "保存中…").then(function (v) {
      saving = false;
      conflictNote = false;
      adopt(v);
      FIELDS.forEach(function (f) { f.el.value = saved[f.key]; });
      update();
      say("已生效，只影响之后发起的上传。", false);
      resultEl.focus();
      C.toast("JFrog 仓库路径已保存");
    }, function (err) {
      saving = false;
      if (isConflict(err)) {
        // Someone else saved since this page loaded: say so, show
        // their values, keep ours in the fields — no silent overwrite.
        say("保存失败：" + err.message, true);
        C.api("/api/jfrog/targets/get", {}).then(function (v) {
          adopt(v);
          conflictNote = true;
          say("保存失败：" + err.message + " 上面「当前生效值」已更新为对方保存的值；你的修改还在输入框里，确认后再点「保存」才会覆盖。", true);
          update();
        }, function () { update(); });
      } else {
        if (err.status === 400 || C.code(err) === "bad_request") { invalidMsg = err.message; markInvalid(true); }
        say("保存失败：" + err.message, true);
      }
      update();
      resultEl.focus();
    });
  });

  update();
  preview(false);
})();
