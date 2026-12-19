/* rc6 Batch 6: Independent file sharing area script. */
(function () {
  "use strict";
  var root = document.getElementById("share-app");
  if (!root) return;

  var C = window.VRC || (window.VRC = {});
  var esc = C.esc || function (s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) {
      return ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c];
    });
  };

  var curPath = root.getAttribute("data-path") || "";
  var canManage = root.getAttribute("data-can-manage") === "1";
  var isAdmin = root.getAttribute("data-admin") === "1";
  var csrf = root.getAttribute("data-csrf") || "";

  var manageBar = document.getElementById("share-manage-bar");
  if (manageBar && canManage) manageBar.hidden = false;
  var adminQuota = document.getElementById("share-admin-quota");
  if (adminQuota && isAdmin) adminQuota.hidden = false;

  function fmtBytes(n) {
    n = Number(n || 0);
    if (n >= 1073741824) return (n / 1073741824).toFixed(2) + " GB";
    if (n >= 1048576) return (n / 1048576).toFixed(2) + " MB";
    if (n >= 1024) return (n / 1024).toFixed(1) + " KB";
    return n + " B";
  }

  function setMsg(text, isErr) {
    var el = document.getElementById("share-msg");
    if (!el) return;
    el.textContent = text || "";
    el.className = "msg " + (isErr ? "err" : "info");
  }

  function renderCrumbs(p) {
    var el = document.getElementById("share-crumbs");
    if (!el) return;
    var h = '<a href="/share">共享区</a>';
    if (p) {
      var acc = "";
      p.split("/").forEach(function (seg) {
        acc = acc ? acc + "/" + seg : seg;
        h += ' <span class="sep">/</span> <a href="/share/' + encodeURIComponent(acc).replace(/%2F/g, "/") + '">' + esc(seg) + "</a>";
      });
    }
    el.innerHTML = h;
  }

  function renderQuota(used, quota) {
    var txt = document.getElementById("share-quota-text");
    var bar = document.getElementById("share-quota-bar");
    var pct = quota > 0 ? Math.min(100, Math.round((used / quota) * 100)) : 0;
    if (txt) txt.textContent = "已用 " + fmtBytes(used) + " / 配额 " + fmtBytes(quota) + "（" + pct + "%）";
    if (bar) bar.style.width = pct + "%";
  }

  var getJSON = C.getJSON || function (url) {
    return window.fetch(url, { method: "GET" })
      .then(function (r) { return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || "加载失败"); return d; }); });
  };

  // Redesign v2 D2/D3: names in the current folder (same-name check
  // before upload) and a JSON POST helper that keeps the error code.
  var lastItems = [];
  // Undo toasts still on screen, by trash session: a manual restore
  // from the trash card closes the matching one (review P2-5).
  var undoToasts = {};
  function failToast(msg) {
    setMsg(msg, true);
    if (C.toast) C.toast(msg, { error: true });
  }
  function postJSON(url, body) {
    return window.fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
      body: JSON.stringify(body || {})
    }).then(function (r) {
      return r.json().then(function (d) {
        if (!r.ok) { var e = new Error(d.error || "操作失败"); e.code = d.code; throw e; }
        return d;
      });
    });
  }
  function confirmAsk(opts) {
    if (C.confirm) return C.confirm(opts);
    return Promise.resolve(false);
  }

  function loadList() {
    renderCrumbs(curPath);
    getJSON("/api/share/list?path=" + encodeURIComponent(curPath))
      .then(function (d) {
        renderQuota(d.used_bytes || 0, d.quota_bytes || 0);
        var items = d.items || [];
        lastItems = items;
        var body = document.getElementById("share-list-body");
        if (!items.length) {
          body.innerHTML = '<div class="empty"><h3>当前目录为空</h3><p>未登录可直接浏览和下载共享区文件；管理员可上传文件。</p></div>';
          return;
        }
        var h = '<table class="table" style="width:100%;border-collapse:collapse"><thead><tr><th style="text-align:left;padding:10px 8px">名称</th><th style="text-align:right;padding:10px 8px">大小</th><th style="text-align:left;padding:10px 8px">修改时间</th><th style="text-align:right;padding:10px 8px">操作</th></tr></thead><tbody>';
        items.forEach(function (it) {
          var encRel = encodeURIComponent(it.rel).replace(/%2F/g, "/");
          var nameCell = it.is_dir
            ? '<a href="/share/' + encRel + '" style="font-weight:600">' + esc(it.name) + '/</a>'
            : '<a href="/share-raw/' + encRel + '">' + esc(it.name) + '</a>';
          var ops = it.is_dir
            ? '<a class="btn btn-sm" href="/share/' + encRel + '">打开</a>'
            : '<a class="btn btn-sm" href="/share-raw/' + encRel + '">下载</a>';
          if (canManage) {
            ops += ' <button type="button" class="btn btn-sm btn-danger share-del-btn" data-rel="' + esc(it.rel) + '">删除</button>';
          }
          h += '<tr class="share-row"><td style="padding:10px 8px">' + nameCell +
            '</td><td class="mono" style="text-align:right;padding:10px 8px">' + (it.is_dir ? "—" : esc(it.size_str)) +
            '</td><td class="muted" style="padding:10px 8px">' + esc(it.mod_time) +
            '</td><td style="text-align:right;padding:10px 8px">' + ops + '</td></tr>';
        });
        body.innerHTML = h + "</tbody></table>";
        body.querySelectorAll(".share-del-btn").forEach(function (btn) {
          btn.addEventListener("click", function () {
            var rel = btn.getAttribute("data-rel");
            var it = null;
            lastItems.forEach(function (x) { if (x.rel === rel) it = x; });
            var isDir = !!(it && it.is_dir);
            confirmAsk({
              level: isDir ? 2 : 1,
              title: "删除" + (isDir ? "文件夹" : "文件") + "「" + (it ? it.name : rel) + "」？",
              lead: isDir ? "文件夹里的全部内容会一起移入共享区回收区。" : "文件会移入共享区回收区。",
              cons: ["在回收区保留一段时间，期间可以恢复", "下载链接会立即失效"],
              confirmText: "删除",
              danger: true
            }).then(function (ok) {
              if (!ok) return;
              postJSON("/api/share/delete", { path: rel })
                .then(function (d) {
                  setMsg("", false);
                  loadList();
                  loadTrash();
                  var undo = function () {
                    delete undoToasts[d.trash_session];
                    postJSON("/api/share/trash/restore", { session: d.trash_session })
                      .then(function () { setMsg("已恢复 " + rel, false); loadList(); loadTrash(); })
                      .catch(function (e) { failToast(e.message); });
                  };
                  if (C.toast) undoToasts[d.trash_session] = C.toast("已删除「" + (it ? it.name : rel) + "」", { undo: undo, ms: 10000 });
                  else setMsg("已删除 " + rel + "（可在回收区恢复）", false);
                })
                .catch(function (e) { setMsg(e.message, true); });
            });
          });
        });
      })
      .catch(function (e) {
        var body = document.getElementById("share-list-body");
        if (body) body.innerHTML = '<div class="empty"><h3>加载失败</h3><p>' + esc(e.message) + "</p></div>";
      });
  }

  var btnUp = document.getElementById("btn-share-upload");
  if (btnUp) {
    btnUp.addEventListener("click", function () {
      var inp = document.getElementById("inp-share-file");
      if (!inp || !inp.files || !inp.files.length) { setMsg("请先选择要上传的文件", true); return; }
      var file = inp.files[0];
      // Redesign v2 D3: a same-name file is never replaced silently.
      // A same-name FOLDER cannot be replaced by a file (review P2-3).
      if (lastItems.some(function (x) { return x.is_dir && x.name === file.name; })) {
        setMsg("当前目录已有同名文件夹「" + file.name + "」，请先改文件名再上传", true);
        return;
      }
      var clash = lastItems.some(function (x) { return !x.is_dir && x.name === file.name; });
      var askReplace = function () {
        return confirmAsk({
          level: 2,
          title: "替换「" + file.name + "」？",
          lead: "当前目录已有同名文件。",
          cons: ["旧文件会先移入共享区回收区，可以恢复"],
          confirmText: "替换",
          danger: true
        });
      };
      var send = function (overwrite) {
        var fd = new FormData();
        fd.append("path", curPath);
        if (overwrite) fd.append("overwrite", "1");
        fd.append("file", file);
        btnUp.disabled = true;
        return window.fetch("/api/share/upload", {
          method: "POST",
          headers: { "X-CSRF-Token": csrf },
          body: fd
        }).then(function (r) { return r.json().then(function (d) { if (!r.ok) { var e = new Error(d.error || "上传失败"); e.code = d.code; throw e; } return d; }); })
          .then(function (d) { inp.value = ""; setMsg((overwrite ? "已替换 " : "已上传 ") + d.rel, false); loadList(); if (overwrite) loadTrash(); })
          .catch(function (e) {
            if (e.code === "exists" && !overwrite) {
              return askReplace().then(function (ok) { if (ok) return send(true); setMsg("已取消，未替换", false); });
            }
            setMsg(e.message, true);
          })
          .finally(function () { btnUp.disabled = false; });
      };
      if (clash) {
        askReplace().then(function (ok) { if (ok) send(true); else setMsg("已取消，未替换", false); });
      } else {
        send(false);
      }
    });
  }

  var btnMk = document.getElementById("btn-share-mkdir");
  if (btnMk) {
    btnMk.addEventListener("click", function () {
      var inp = document.getElementById("inp-share-mkdir");
      var name = inp ? inp.value.trim() : "";
      if (!name) { setMsg("请输入目录名", true); return; }
      var rel = curPath ? curPath + "/" + name : name;
      window.fetch("/api/share/mkdir", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify({ path: rel })
      }).then(function (r) { return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || "新建目录失败"); return d; }); })
        .then(function () { inp.value = ""; setMsg("已新建目录 " + rel, false); loadList(); })
        .catch(function (e) { setMsg(e.message, true); });
    });
  }

  var btnQ = document.getElementById("btn-save-quota");
  if (btnQ) {
    btnQ.addEventListener("click", function () {
      var inp = document.getElementById("inp-share-quota");
      var gb = parseFloat(inp ? inp.value : "");
      if (!gb || gb <= 0) { setMsg("请输入大于 0 的配额（GB）", true); return; }
      window.fetch("/api/share/quota", {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
        body: JSON.stringify({ quota_gb: gb })
      }).then(function (r) { return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || "调整失败"); return d; }); })
        .then(function () { setMsg("共享区配额已更新为 " + gb + " GB", false); loadList(); })
        .catch(function (e) { setMsg(e.message, true); });
    });
  }

  // Redesign v2 D2: the share trash, restorable by any manager.
  function loadTrash() {
    var box = document.getElementById("share-trash-body");
    if (!box || !canManage) return;
    postJSON("/api/share/trash/list", {})
      .then(function (d) {
        var items = d.items || [];
        var hint = document.getElementById("share-trash-hint");
        if (hint) hint.textContent = "删除和被替换的文件在这里保留 " + (d.retention_days || 0) + " 天，到期自动清除。";
        if (!items.length) { box.innerHTML = '<p class="muted">回收区是空的</p>'; return; }
        var h = '<table class="table" style="width:100%;border-collapse:collapse"><thead><tr><th style="text-align:left;padding:8px">原位置</th><th style="text-align:left;padding:8px">原因</th><th style="text-align:left;padding:8px">操作人</th><th style="text-align:left;padding:8px">到期</th><th style="text-align:right;padding:8px">操作</th></tr></thead><tbody>';
        items.forEach(function (it) {
          h += '<tr class="share-row"><td style="padding:8px">' + esc(it.rel) + (it.is_dir ? "/" : "") +
            '</td><td style="padding:8px">' + (it.kind === "replace" ? "被替换" : "删除") +
            '</td><td style="padding:8px">' + esc(it.operator) +
            '</td><td class="muted" style="padding:8px">' + esc(it.expires_at) +
            '</td><td style="text-align:right;padding:8px"><button type="button" class="btn btn-sm share-restore-btn" data-session="' + esc(it.session) + '">恢复</button></td></tr>';
        });
        box.innerHTML = h + "</tbody></table>";
        box.querySelectorAll(".share-restore-btn").forEach(function (b) {
          b.addEventListener("click", function () {
            b.disabled = true;
            var sess = b.getAttribute("data-session");
            postJSON("/api/share/trash/restore", { session: sess })
              .then(function (d) {
                if (typeof undoToasts[sess] === "function") undoToasts[sess]();
                delete undoToasts[sess];
                setMsg("已恢复 " + d.rel, false); loadList(); loadTrash();
              })
              .catch(function (e) { failToast(e.message); b.disabled = false; });
          });
        });
      })
      .catch(function (e) { box.innerHTML = '<p class="msg err">' + esc(e.message) + "</p>"; });
  }
  var trashCard = document.getElementById("share-trash-card");
  if (trashCard && canManage) trashCard.hidden = false;

  loadList();
  loadTrash();
})();
