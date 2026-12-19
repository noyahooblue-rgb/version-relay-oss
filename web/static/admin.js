
// DEPRECATED (Redesign v2): /admin/users now loads /static/dist/admin.js
// (built from web/src/admin/main.tsx). This legacy file stays on disk only
// for pre-redesign static source tests (e.g. rc2_fixes_test.go).
//
// admin.js — 版本管理员 page (contract §7; M5 UI over the M2.5
// admin APIs, aligned to prototype v2 at 0.8.2 UI group 2).
//
// One list, one sheet for create/edit. The locked capsule shows
// only 「已锁定」 (the expiry goes to its tooltip). Duplicate display
// names warn but never block (S8). Redesign v2 (12-19): accounts are
// no longer bound to IPs — the IP column, the IP editor, the
// transition banner and the config-file whitelist card are gone.
//
// Group 2:
//   - rows carry the prototype's main action (编辑 / 解锁 for a
//     locked one) next to the 「更多」
//     menu (重置密码… · 启用 / 禁用… · 删除账号…); the last active
//     system administrator's 禁用 / 删除 are aria-disabled with the
//     reason (components.md §13) — the server still decides;
//   - row menus are delegated on #admin-rows (they are re-rendered
//     after every load, so app.js's load-time menu wiring never
//     sees them): click toggles, outside click closes, Esc closes
//     and returns focus to the menu button (K3);
//   - a dialog opened from a row menu hands focus back to that
//     row's menu button when it closes, also after the list
//     re-rendered (K2 for this page);
//   - capsules via C.cap, icons via C.icon (CR-A landed at g2
//     integration; the unlock glyph was unified into the shared
//     set by the design-consistency pass, G-14), every refusal
//     shown with the server's text (§0.2).
(function () {
  "use strict";
  var C = window.VRC || (window.VRC = {});
  var rowsEl = document.getElementById("admin-rows");
  if (!rowsEl) return;
  var users = [];
  var editing = null; // user view being edited; null = create

  // CR-A landed at g2 integration: more / key / eye-off / monitor
  // / clock live in the shared C.ICON_PATHS (app.js). G-14
  // (design-consistency pass): the page-local unlock copy is
  // deleted — the shared unlock glyph IS the prototype path this
  // page used to carry (rect 10/rx2.5, shackle 7.8-1.3).

  // ---------- status capsule (dictionary a-ok / a-off / a-lock) ----------
  // Tones per components.md §2 (账号): 正常 green, 已锁定 red
  // (lock glyph), 已禁用 blue-grey.
  var STATUS = {
    "正常": ["sealed", "正常"],
    "已锁定": ["danger", "已锁定"],
    "已禁用": ["idle", "已禁用"]
  };
  var STATUS_ICONS = {
    sealed: C.icon("check-circle"),
    danger: C.icon("lock"),
    idle: C.icon("eye-off")
  };
  function statusOf(u) { return u.status || "正常"; }
  function capFor(u) {
    var st = statusOf(u);
    var m = STATUS[st] || ["idle", st];
    var opts = { icons: STATUS_ICONS };
    // The lock expiry goes to the tooltip, never into the capsule
    // text; tip makes the capsule focusable (keyboard parity).
    if (st === "已锁定" && u.locked_until) { opts.tip = "锁定至 " + C.fmtTime(u.locked_until); opts.tipTitle = "已锁定"; }
    return C.cap(m[0], m[1], opts);
  }
  function activeAdmins() {
    return users.filter(function (u) { return u.role === "admin" && statusOf(u) !== "已禁用"; }).length;
  }
  function isLastAdmin(u) { return u.role === "admin" && statusOf(u) !== "已禁用" && activeAdmins() <= 1; }
  var LAST_ADMIN = "最后一个系统管理员不能被禁用、删除或降级";
  function byLogin(login) { return users.filter(function (x) { return x.login === login; })[0]; }

  // ---------- list ----------
  function menuItem(act, icon, label, disabledWhy, cls) {
    return '<button type="button" role="menuitem" data-act="' + act + '"' + (cls ? ' class="' + cls + '"' : "") +
      (disabledWhy ? ' aria-disabled="true" data-tip="' + C.esc(disabledWhy) + '"' : "") + ">" + icon +
      "<span>" + label + (disabledWhy ? "<small>" + C.esc(disabledWhy) + "</small>" : "") + "</span></button>";
  }
  function rowHtml(u) {
    var st = statusOf(u);
    var last = u.last_login_at
      ? C.fmtTime(u.last_login_at) + (u.last_login_ip ? '<br><span class="mono">' + C.esc(u.last_login_ip) + "</span>" : "")
      : '<span class="muted">从未登录</span>';
    var lastAdmin = isLastAdmin(u);
    var main = st === "已锁定"
      ? '<button type="button" class="btn btn-sm btn-soft" data-act="unlock">' + C.icon("unlock") + "解锁</button>"
      : '<button type="button" class="btn btn-sm" data-act="edit">编辑</button>';
    var name = u.display_name || u.login;
    return '<div class="arow" role="row" data-login="' + C.esc(u.login) + '">' +
      '<span class="nm" role="cell"><span class="avatar" aria-hidden="true">' + C.esc(name.slice(0, 1).toUpperCase()) + "</span>" +
      '<span class="adm-nm"><span>' + C.esc(name) + (u.self ? ' <span class="adm-me">你</span>' : "") + "</span>" +
      '<span class="sub-login">' + C.esc(u.login) + "</span></span></span>" +
      '<span class="login" role="cell">' + C.esc(u.login) + "</span>" +
      '<span class="rolec" role="cell"><span class="role' + (u.role === "admin" ? " sys" : "") + '">' +
      (u.role === "admin" ? C.icon("key") : "") + C.esc(u.role_label || (u.role === "admin" ? "系统管理员" : "版本管理员")) + "</span></span>" +
      '<span role="cell">' + capFor(u) + "</span>" +
      '<span class="last" role="cell">' + last + "</span>" +
      '<span class="ops" role="cell">' + main + '<span class="menu-wrap">' +
      '<button type="button" class="btn btn-ghost btn-sm btn-icon" data-menu-btn aria-haspopup="menu" aria-expanded="false" aria-label="「' + C.esc(name) + '」的更多操作" data-tip="更多">' + C.icon("more") + "</button>" +
      '<span class="menu glass glass-strong" role="menu">' +
      (st === "已锁定" ? menuItem("edit", C.icon("file-plain"), "编辑") : "") +
      menuItem("reset", C.icon("key"), "重置密码…") +
      (st === "已禁用"
        ? menuItem("enable", C.icon("check-circle"), "启用账号")
        : menuItem("disable", C.icon("eye-off"), "禁用账号…", lastAdmin ? LAST_ADMIN : "")) +
      "<hr>" + menuItem("delete", C.icon("trash"), "删除账号…", lastAdmin ? LAST_ADMIN : "", "danger") +
      "</span></span></span></div>";
  }
  function render() {
    var n = document.getElementById("adm-count");
    if (n) n.textContent = users.length ? users.length + " 个账号" : "";
    if (!users.length) {
      rowsEl.innerHTML = '<div class="empty"><h3>还没有账号</h3><p>点右上角「新增版本管理员」添加第一个。</p></div>';
      return;
    }
    rowsEl.innerHTML = ordered(users).map(rowHtml).join("");
  }
  // #13 (0.8.3 第三批): the signed-in account first, the rest by
  // login name (code-point order: login names are ASCII).
  function ordered(list) {
    return list.slice().sort(function (a, b) {
      if (!!a.self !== !!b.self) return a.self ? -1 : 1;
      var x = String(a.login || ""), y = String(b.login || "");
      return x < y ? -1 : x > y ? 1 : 0;
    });
  }

  // ---------- row menus: delegated (K3) ----------
  function closeMenus(except) {
    if (C.closeAllMenus) {
      C.closeAllMenus(except);
      return;
    }
    rowsEl.querySelectorAll(".menu.is-open").forEach(function (m) {
      if (m === except) return;
      m.classList.remove("is-open");
      var b = m.parentNode.querySelector("[data-menu-btn]");
      if (b) b.setAttribute("aria-expanded", "false");
    });
  }
  // Where focus goes once a row action is over: {login, sel} —
  // the row's menu button for a menu pick, the same inline button
  // for 编辑 / 解锁 — looked up again after the list
  // re-rendered (the old buttons are gone by then).
  var returnTo = null;
  function focusRowButton(t) {
    if (!t || !t.login) return;
    var row = rowsEl.querySelector('.arow[data-login="' + (window.CSS && CSS.escape ? CSS.escape(t.login) : t.login) + '"]');
    var b = row && (row.querySelector(t.sel) || row.querySelector("[data-menu-btn]"));
    if (b) b.focus();
  }
  function focusLost() {
    var a = document.activeElement;
    return !a || a === document.body || !document.contains(a) ||
      !!(a.closest && (a.closest(".menu") || a.closest('[aria-hidden="true"]')));
  }
  // A dialog's own focus return targets the (now hidden or
  // re-rendered) trigger; land on the row's button instead.
  function settleFocus() {
    var t = returnTo;
    returnTo = null;
    if (focusLost()) focusRowButton(t);
  }
  rowsEl.addEventListener("click", function (e) {
    var btn = e.target.closest && e.target.closest("[data-menu-btn]");
    if (btn) {
      e.stopPropagation();
      var menu = btn.parentNode.querySelector(".menu");
      closeMenus(menu);
      var open = menu.classList.toggle("is-open");
      btn.setAttribute("aria-expanded", open ? "true" : "false");
      return;
    }
    var item = e.target.closest && e.target.closest("[data-act]");
    if (!item) return;
    if (item.getAttribute("aria-disabled") === "true") { e.preventDefault(); return; }
    var row = item.closest(".arow");
    var u = row && byLogin(row.getAttribute("data-login"));
    var fromMenu = !!item.closest(".menu");
    closeMenus();
    if (!u) return;
    returnTo = { login: u.login, sel: fromMenu ? "[data-menu-btn]" : '.ops > [data-act="' + item.getAttribute("data-act") + '"]' };
    rowAction(item.getAttribute("data-act"), u, item);
  });
  document.addEventListener("click", function (e) {
    if (!rowsEl.contains(e.target) || !(e.target.closest && e.target.closest(".menu-wrap"))) closeMenus();
  });
  document.addEventListener("keydown", function (e) {
    if (e.key !== "Escape") return;
    var open = rowsEl.querySelector(".menu.is-open");
    if (!open) return;
    var btn = open.parentNode.querySelector("[data-menu-btn]");
    closeMenus();
    if (btn) btn.focus();
    e.stopPropagation();
  }, true);

  // ---------- row actions ----------
  function done(text) { C.toast(text); return load(); }
  function failed(prefix) { return function (e) { C.toast(prefix + e.message, { error: true }); settleFocus(); }; }
  function rowAction(act, u, trigger) {
    if (act === "edit") { openSheet(u, trigger); return; }
    if (act === "reset") {
      var bodyHtml = '<label class="lf">给「' + C.esc(u.display_name) + "」设置新密码" +
        '<span class="field"><input id="rp-new" type="password" class="sans" autocomplete="new-password"></span></label>' +
        '<p class="msg info">重置后该账号的全部登录立即失效。</p>';
      var el = null;
      // M-2（设计一致性批）：重置密码不是危险操作（主按钮、无 danger），
      // 且不足 12 位时确认按钮禁用——不再有「空提交再 toast 报错」路径。
      var p = C.confirm({ title: "重置密码", level: 2, bodyHtml: bodyHtml, confirmText: "重置密码" });
      // The modal is in the DOM synchronously; grab the field to
      // read on confirm. Initial focus is the shared confirm's
      // job since CR-C (g2 integration): form dialogs start in
      // their first input.
      el = document.getElementById("rp-new");
      var okBtn = document.querySelector('.modal [data-act="ok"]');
      if (okBtn && el) {
        okBtn.disabled = true;
        el.addEventListener("input", function () { okBtn.disabled = el.value.length < 12; });
      }
      p.then(function (ok) {
        if (!ok) { settleFocus(); return; }
        var pw = el ? el.value : "";
        if (!pw || pw.length < 12) { settleFocus(); return; } // unreachable while the button is gated
        C.api("/api/admin/users/reset-password", { login: u.login, password: pw })
          .then(function () { return done("已重置「" + u.display_name + "」的密码，其全部登录已失效"); })
          .catch(failed("重置失败："));
      });
      return;
    }
    if (act === "unlock") {
      // 解锁 disappears with the lock: land on the row's 编辑.
      returnTo = { login: u.login, sel: '.ops > [data-act="edit"]' };
      C.api("/api/admin/users/unlock", { login: u.login })
        .then(function () { return done("已解除锁定"); })
        .catch(failed("解锁失败："));
      return;
    }
    if (act === "disable" || act === "enable") {
      var dis = act === "disable";
      C.confirm({
        title: (dis ? "禁用" : "启用") + "账号「" + u.display_name + "」？",
        level: 2,
        cons: dis ? ["禁用后该账号立即不能登录，正在登录的会话也会失效。"] : ["启用后该账号可以重新登录。"],
        confirmText: dis ? "禁用" : "启用",
        danger: dis
      }).then(function (ok) {
        if (!ok) { settleFocus(); return; }
        C.api("/api/admin/users/set-disabled", { login: u.login, disabled: dis })
          .then(function () { return done(dis ? "已禁用" : "已启用"); })
          .catch(failed("操作失败："));
      });
      return;
    }
    if (act === "delete") {
      // §0.3 grade 3: type the login name (copy button + live
      // mismatch hint are the shared confirm's).
      C.confirm({
        title: "删除账号「" + u.display_name + "」？",
        level: 3,
        cons: ["删除后该登录名不能再被注册使用（防顶替），其全部登录立即失效。", "操作记录里的历史署名保留不变。"],
        confirmText: "删除账号",
        danger: true,
        requireText: u.login
      }).then(function (ok) {
        if (!ok) { settleFocus(); return; }
        returnTo = null;
        C.api("/api/admin/users/delete", { login: u.login, confirm_login: u.login })
          .then(function () {
            return done("已删除账号").then(function () {
              var nb = document.getElementById("btn-new-user");
              if (nb) nb.focus();
            });
          })
          .catch(failed("删除失败："));
      });
    }
  }

  // ---------- sheet ----------
  var scrim = document.getElementById("user-scrim");
  var sheet = document.getElementById("user-sheet");
  // Focus management (M5 post-review C1): opening moves
  // focus to the first field, Escape closes, and closing returns
  // focus to whatever opened the sheet (a row's menu button when
  // it was opened from a menu item). The closed sheet is
  // visibility:hidden, so it never enters the Tab order.
  var sheetTrigger = null;
  function openSheetEl(trigger) {
    sheetTrigger = trigger || document.activeElement;
    scrim.classList.add("is-open");
    sheet.classList.add("is-open");
    sheet.setAttribute("aria-hidden", "false");
    var first = sheet.querySelector("#f-name") || sheet.querySelector("input, button");
    if (first) first.focus();
  }
  // reloading: the list re-renders next, load() settles focus.
  function closeSheetEl(reloading) {
    if (!sheet.classList.contains("is-open")) return;
    scrim.classList.remove("is-open");
    sheet.classList.remove("is-open");
    sheet.setAttribute("aria-hidden", "true");
    var trig = sheetTrigger;
    sheetTrigger = null;
    if (reloading === true) return;
    if (returnTo) { settleFocus(); return; }
    if (trig && trig.focus && document.contains(trig)) trig.focus();
  }
  document.getElementById("sheet-close").addEventListener("click", function () { closeSheetEl(); });
  document.getElementById("sheet-cancel").addEventListener("click", function () { closeSheetEl(); });
  scrim.addEventListener("click", function () { closeSheetEl(); });
  document.addEventListener("keydown", function (e) {
    if (e.key === "Escape" && !document.querySelector(".modal")) closeSheetEl();
  });

  var nameInput = document.getElementById("f-name");
  nameInput.addEventListener("input", function () {
    // S8: duplicate display names warn, never block.
    var warn = document.getElementById("f-name-warn");
    var v = nameInput.value.trim();
    var dup = v && users.some(function (u) {
      return u.display_name === v && (!editing || u.login !== editing.login);
    });
    warn.hidden = !dup;
    if (dup) warn.textContent = "已有账号也叫这个名字，操作记录里会不好区分（可以照常保存）。";
  });

  function openSheet(u, trigger) {
    editing = u || null;
    document.getElementById("sheet-title").textContent = u
      ? "编辑「" + (u.display_name || u.login) + "」"
      : "新增版本管理员";
    document.getElementById("sheet-sub").textContent = u
      ? "登录名 " + u.login + "（不可改）。"
      : "一人一账号：姓名、登录名、初始密码、角色。";
    document.getElementById("f-name").value = u ? u.display_name : "";
    document.getElementById("f-name-warn").hidden = true;
    var loginEl = document.getElementById("f-login");
    loginEl.value = u ? u.login : "";
    loginEl.disabled = !!u;
    document.getElementById("f-login-field").classList.toggle("is-readonly", !!u);
    document.getElementById("f-login-note").textContent = u ? "创建后不能修改" : "字母、数字、点、下划线、短横线";
    document.getElementById("f-pass-wrap").style.display = u ? "none" : "";
    document.getElementById("f-pass").value = "";
    var lastAdmin = u && isLastAdmin(u);
    sheet.querySelectorAll('input[name="f-role"]').forEach(function (r) {
      r.checked = r.value === (u ? u.role : "manager");
      r.disabled = !!lastAdmin && r.value === "manager";
    });
    document.getElementById("f-role-note").textContent = lastAdmin ? LAST_ADMIN : "系统管理员还能管理账号、修改 JFrog 仓库路径和存储上限。";
    document.getElementById("sheet-msg").hidden = true;
    openSheetEl(trigger);
  }
  document.getElementById("btn-new-user").addEventListener("click", function (e) { returnTo = null; openSheet(null, e.currentTarget); });

  document.getElementById("sheet-save").addEventListener("click", function () {
    var msgEl = document.getElementById("sheet-msg");
    var saveBtn = document.getElementById("sheet-save");
    function fail(text) {
      msgEl.hidden = false;
      msgEl.textContent = text;
    }
    msgEl.hidden = true;
    var name = document.getElementById("f-name").value.trim();
    var role = (sheet.querySelector('input[name="f-role"]:checked') || {}).value || "manager";
    if (!name) { fail("姓名必填。"); document.getElementById("f-name").focus(); return; }
    function submit() {
      var req, path;
      if (editing) {
        path = "/api/admin/users/update";
        req = { login: editing.login, display_name: name, role: role };
      } else {
        path = "/api/admin/users/create";
        var login = document.getElementById("f-login").value.trim();
        var pw = document.getElementById("f-pass").value;
        if (!login) { fail("登录名必填。"); return; }
        if (!pw) { fail("初始密码必填。"); return; }
        req = { display_name: name, login: login, password: pw, role: role };
      }
      var wasEditing = editing;
      C.busy(saveBtn, C.api(path, req), "保存中…").then(function () {
        if (!wasEditing) returnTo = null;
        closeSheetEl(true);
        if (!wasEditing) document.getElementById("btn-new-user").focus();
        C.toast(wasEditing ? "已保存" : "账号已创建");
        load();
      }).catch(function (e) { fail(e.message); });
    }
    submit();
  });

  // ---------- load ----------
  function load() {
    return C.api("/api/admin/users/list", {}).then(function (resp) {
      users = resp.users || [];
      render();
      settleFocus();
    }).catch(function (e) {
      // 0.8.6 E: resetting your own password ends your login on purpose — the confirm dialog
      // says so. The re-read that follows then answers 401, which
      // used to land here as a bare 「加载失败」 on a page that no
      // longer belongs to anyone. Say what happened and go to the
      // login page (a reload is answered with it).
      if (e && e.status === 401) {
        // The jump goes through the gate (C.autoReload); this page
        // has no beat of its own, so a held-back jump is not retried:
        // the message then asks for a manual refresh instead.
        var jumping = C.autoReload("session-ended", null, 1800);
        rowsEl.innerHTML = '<div class="empty"><h3>登录已失效</h3><p>账号信息已修改（或登录已过期），需要重新登录。' +
          (jumping ? "页面即将跳转…" : "你还有没处理完的输入或打开的窗口，处理完后请手动刷新页面。") + "</p></div>";
        return;
      }
      rowsEl.innerHTML = '<div class="empty"><h3>加载失败</h3><p>' + C.esc(e.message) + "</p></div>";
    });
  }
  // ---------- API tokens (0.9.1 decision A) ----------
  var tokListEl = document.getElementById("tok-list");
  var tokBtn = document.getElementById("btn-create-token");
  var tokErr = document.getElementById("tok-err");
  var tokBox = document.getElementById("tok-created-box");
  var tokPlain = document.getElementById("tok-created-plain");
  function loadTokens() {
    if (!tokListEl) return;
    C.api("/api/admin/tokens/list", {})
      .then(function (resp) {
        var list = (resp && resp.tokens) || [];
        if (!list.length) {
          tokListEl.innerHTML = '<p class="muted t13">暂无 API 令牌。</p>';
          return;
        }
        tokListEl.innerHTML = list.map(function (tk) {
          var st = tk.revoked ? "已吊销" : "有效";
          var sc = (tk.scopes || []).join(", ");
          var btn = tk.revoked ? "" : ' <button type="button" class="btn btn-sm" data-revoke-tok="' + C.esc(tk.id) + '">吊销</button>';
          return '<div class="row row-wrap" style="padding:6px 0;border-top:1px solid var(--line)">' +
            '<b>' + C.esc(tk.name) + '</b> <span class="mono muted">' + C.esc(tk.prefix || tk.id) + '</span>' +
            ' <span class="muted">权限: ' + C.esc(sc) + '</span>' +
            ' <span class="grow"></span><span>' + st + '</span>' + btn + '</div>';
        }).join("");
      }).catch(function () {
        tokListEl.innerHTML = '<p class="muted t13">令牌列表加载失败。</p>';
      });
  }
  if (tokBtn) {
    tokBtn.addEventListener("click", function () {
      if (tokErr) tokErr.hidden = true;
      var name = (document.getElementById("tok-name").value || "").trim();
      var scopes = [];
      document.querySelectorAll('input[name="tok-scope"]:checked').forEach(function (el) { scopes.push(el.value); });
      var ipsRaw = (document.getElementById("tok-ips").value || "").trim();
      var ips = ipsRaw ? ipsRaw.split(",").map(function (x) { return x.trim(); }).filter(Boolean) : [];
      var ttl = parseInt(document.getElementById("tok-ttl").value, 10) || 90;
      C.api("/api/admin/tokens/create", { name: name, scopes: scopes, allowed_ips: ips, ttl_days: ttl })
        .then(function (resp) {
          if (tokPlain && tokBox && resp && resp.plaintext) {
            tokPlain.textContent = resp.plaintext;
            tokBox.hidden = false;
          }
          document.getElementById("tok-name").value = "";
          loadTokens();
        }).catch(function (e) {
          if (tokErr) { tokErr.textContent = (e && e.message) || "创建失败"; tokErr.hidden = false; }
        });
    });
  }
  if (tokListEl) {
    tokListEl.addEventListener("click", function (ev) {
      var btn = ev.target.closest("[data-revoke-tok]");
      if (!btn) return;
      var id = btn.getAttribute("data-revoke-tok");
      C.api("/api/admin/tokens/revoke", { id: id }).then(function () { loadTokens(); });
    });
  }
  load();
  loadTokens();
})();
