(function () {
  var C = window.VRC || (window.VRC = {});
  var cfg = window.__VR_PKG__ || {};
  if (!cfg.enabled) return;

  var ARCHIVE_RE = /\.(zip|jar|war|ear|exe)$/i;
  var curRel = "";
  var curDir = "";
  var curEntries = [];
  var searchTimer = null;
  var statusTimer = null;
  var previewTimer = null;

  // One request at a time for the list and one for the preview: a newer
  // click cancels the older one, so a late answer never overwrites what
  // the reader asked for last, and the server stops working on it.
  var listReq = null;
  var previewReq = null;
  // A random number for this page. The server uses it only to replace
  // this page's previous preview.
  var cid = Array.prototype.map.call(window.crypto.getRandomValues(new Uint8Array(16)), function (b) {
    return ("0" + b.toString(16)).slice(-2);
  }).join("");

  function getJSON(path, signal) {
    return C.request(path + "&cid=" + cid, { method: "GET", headers: { "Accept": "application/json" }, credentials: "same-origin", signal: signal });
  }
  function startList() {
    if (listReq) listReq.abort();
    listReq = new AbortController();
    return listReq.signal;
  }
  function startPreview() {
    clearInterval(previewTimer);
    if (previewReq) previewReq.abort();
    previewReq = new AbortController();
    return previewReq.signal;
  }

  var backdrop = null;
  var titleEl = null;
  var crumbsEl = null;
  var searchInput = null;
  var progressEl = null;
  var progressTxt = null;
  var progressFill = null;
  var warnEl = null;
  var listEl = null;
  var previewHeadEl = null;
  var previewBodyEl = null;

  function fmtBytes(n) {
    n = Number(n) || 0;
    if (n < 1024) return n + " B";
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + " KB";
    if (n < 1024 * 1024 * 1024) return (n / (1024 * 1024)).toFixed(1) + " MB";
    return (n / (1024 * 1024 * 1024)).toFixed(2) + " GB";
  }

  function tile(ft, icon) {
    return '<span class="tile tile-sm" data-ft="' + ft + '" aria-hidden="true">' + C.icon(icon) + '</span>';
  }

  function highlightText(raw, lang) {
    var esc = C.esc(raw || "");
    if (!lang || lang === "txt" || lang === "log" || lang === "csv") {
      return esc;
    }
    if (lang === "sql") {
      return esc
        .replace(/(--[^\n]*)/g, '<span class="pkg-hl-com">$1</span>')
        .replace(/\b(SELECT|FROM|WHERE|INSERT|INTO|VALUES|UPDATE|SET|DELETE|CREATE|ALTER|TABLE|ADD|COLUMN|PRIMARY|KEY|DEFAULT|AND|OR|ORDER|BY|GROUP|JOIN|LEFT|INNER|ON|AS|IN|IS|NOT|NULL)\b/gi, '<span class="pkg-hl-kw">$1</span>');
    }
    if (lang === "json") {
      return esc
        .replace(/(&quot;[^&]*?&quot;)\s*:/g, '<span class="pkg-hl-kw">$1</span>:')
        .replace(/:\s*(&quot;[^&]*?&quot;)/g, ': <span class="pkg-hl-str">$1</span>')
        .replace(/\b(\d+(?:\.\d+)?)\b/g, '<span class="pkg-hl-num">$1</span>');
    }
    if (lang === "xml") {
      return esc
        .replace(/(&lt;!--[\s\S]*?--&gt;)/g, '<span class="pkg-hl-com">$1</span>')
        .replace(/(&lt;\/?[A-Za-z0-9_:-]+)/g, '<span class="pkg-hl-kw">$1</span>');
    }
    if (lang === "yaml" || lang === "properties") {
      return esc
        .replace(/(^|\n)(\s*#[^\n]*)/g, '$1<span class="pkg-hl-com">$2</span>')
        .replace(/(^|\n)([A-Za-z0-9_.-]+)(\s*[:=])/g, '$1<span class="pkg-hl-kw">$2</span>$3');
    }
    return esc;
  }

  function ensureModal() {
    if (backdrop) return;
    backdrop = document.createElement("div");
    backdrop.className = "pkg-modal-backdrop";
    backdrop.id = "pkg-modal-backdrop";
    backdrop.hidden = true;
    backdrop.innerHTML =
      '<div class="pkg-modal" role="dialog" aria-modal="true" aria-label="包内浏览">' +
        '<div class="pkg-head">' +
          '<div class="grow"><h2>包内浏览</h2><p class="pkg-head-title" id="pkg-title"></p></div>' +
          '<button type="button" class="btn btn-icon btn-ghost" id="pkg-close" aria-label="关闭">' + C.icon("x") + '</button>' +
        '</div>' +
        '<div class="pkg-toolbar">' +
          '<nav class="pkg-crumbs" id="pkg-crumbs" aria-label="包内路径"></nav>' +
          '<label class="field pkg-search-box">' + C.icon("search", "i-sm") +
            '<input type="search" id="pkg-search" class="sans" aria-label="跨层搜索文件名或类名" placeholder="搜索文件名或类名，含内层包">' +
          '</label>' +
        '</div>' +
        '<div class="pkg-progress" id="pkg-progress" hidden>' +
          '<div id="pkg-progress-txt">正在建立包内索引…</div>' +
          '<div class="pkg-progress-bar"><div class="pkg-progress-fill" id="pkg-progress-fill" style="width:10%"></div></div>' +
        '</div>' +
        '<div class="pkg-warn-bar" id="pkg-warn" hidden></div>' +
        '<div class="pkg-body">' +
          '<div class="pkg-list-pane" id="pkg-list"></div>' +
          '<div class="pkg-preview-pane">' +
            '<div class="pkg-preview-head" id="pkg-preview-head"><span class="muted t13">选择左侧文件查看预览或下载</span></div>' +
            '<div class="pkg-preview-body" id="pkg-preview-body"><div class="pkg-note">文本、PDF 和图片可以直接预览，其他文件可以单独下载。</div></div>' +
          '</div>' +
        '</div>' +
      '</div>';
    document.body.appendChild(backdrop);

    titleEl = document.getElementById("pkg-title");
    crumbsEl = document.getElementById("pkg-crumbs");
    searchInput = document.getElementById("pkg-search");
    progressEl = document.getElementById("pkg-progress");
    progressTxt = document.getElementById("pkg-progress-txt");
    progressFill = document.getElementById("pkg-progress-fill");
    warnEl = document.getElementById("pkg-warn");
    listEl = document.getElementById("pkg-list");
    previewHeadEl = document.getElementById("pkg-preview-head");
    previewBodyEl = document.getElementById("pkg-preview-body");

    document.getElementById("pkg-close").addEventListener("click", closeModal);
    backdrop.addEventListener("click", function (ev) {
      if (ev.target === backdrop) closeModal();
    });
    document.addEventListener("keydown", function (ev) {
      if (ev.key === "Escape" && backdrop && !backdrop.hidden) closeModal();
    });
    searchInput.addEventListener("input", function () {
      clearTimeout(searchTimer);
      var q = searchInput.value.trim();
      if (!q) {
        loadTree(curRel, curDir);
        return;
      }
      searchTimer = setTimeout(function () { runSearch(q); }, 180);
    });
  }

  function closeModal() {
    clearInterval(statusTimer);
    clearTimeout(searchTimer);
    startList();
    resetPreview();
    if (backdrop) backdrop.hidden = true;
  }

  function renderCrumbs(dir) {
    var html = '<button type="button" class="pkg-crumb-btn" data-pkg-dir="">根目录</button>';
    if (dir) {
      var acc = "";
      var segs = dir.split("/");
      for (var i = 0; i < segs.length; i++) {
        var seg = segs[i];
        if (!seg) continue;
        if (seg.slice(-1) === "!") {
          acc = acc ? (acc + "/" + seg) : seg;
          var label = seg.slice(0, -1);
          html += '<span class="pkg-crumb-sep">›</span><button type="button" class="pkg-crumb-btn" data-pkg-dir="' + C.esc(acc.slice(0, -1)) + '">' + C.esc(label) + '</button>';
        } else {
          if (acc && acc.slice(-1) === "!") {
            acc = acc + "/" + seg;
          } else {
            acc = acc ? (acc + "/" + seg) : seg;
          }
          html += '<span class="pkg-crumb-sep">›</span><button type="button" class="pkg-crumb-btn" data-pkg-dir="' + C.esc(acc) + '">' + C.esc(seg) + '</button>';
        }
      }
    }
    crumbsEl.innerHTML = html;
    crumbsEl.querySelectorAll("[data-pkg-dir]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        searchInput.value = "";
        loadTree(curRel, btn.getAttribute("data-pkg-dir") || "");
      });
    });
  }

  // search is the search answer, or nothing for a plain folder listing.
  // total: how many the folder holds; the rest is fetched on request.
  function renderRows(entries, search, total) {
    curEntries = entries || [];
    var isSearch = !!search;
    // Said whenever a class may exist but cannot be found here.
    var lib = isSearch && search.lib_jars
      ? '<div class="pkg-note">lib 里的 jar 只列出文件名，里面的类在这里搜不到。已封版的版本可以用页面顶部的搜索查类名。</div>' : "";
    if (!curEntries.length) {
      listEl.innerHTML = '<div class="pkg-note">' + (isSearch ? "未找到匹配的包内文件或类名" : "当前目录为空") + '</div>' + lib;
      return;
    }
    var html = '<div class="pkg-count">' + (isSearch && search.more
      ? "只列出前 " + curEntries.length + " 项，还有更多，请把名字输得更完整"
      : (isSearch ? "找到 " + curEntries.length : "共 " + total) + " 项") + '</div>';
    curEntries.forEach(function (item, idx) {
      var icon = item.is_dir ? tile("folder", "folder") : (item.is_archive ? tile("zip", "ft-zip") : tile("other", "file"));
      var badge = "";
      if (item.not_expanded) {
        badge = '<span class="pkg-badge pkg-badge-warn" title="' + C.esc(item.not_expanded_reason || "这里没展开") + '">这里没展开</span>';
      } else if (item.is_archive && item.expanded) {
        badge = '<span class="pkg-badge pkg-badge-info">嵌套包</span>';
      }
      var sub = isSearch ? '<span class="pkg-row-sub mono">' + C.esc(item.path) + '</span>' : '';
      var dlBtn = "";
      if (!item.is_dir && !item.blocked && item.download_url) {
        dlBtn = '<a class="btn btn-sm btn-ghost pkg-row-dl" href="' + C.esc(item.download_url) + '" download title="只下载此文件（不解压整包）">下载</a>';
      }
      html += '<div class="pkg-row" role="button" tabindex="0" data-pkg-idx="' + idx + '">' +
        icon +
        '<span class="pkg-row-name">' + C.esc(item.name) + sub + '</span>' +
        badge +
        '<span class="pkg-row-size">' + (item.is_dir ? "" : C.esc(fmtBytes(item.size))) + '</span>' +
        dlBtn +
      '</div>';
    });
    var left = isSearch ? 0 : total - curEntries.length;
    if (left > 0) html += '<div class="pkg-note"><button type="button" class="btn btn-sm" id="pkg-more">还有 ' + left + ' 项，继续显示</button></div>';
    listEl.innerHTML = html + lib;
    if (left > 0) document.getElementById("pkg-more").addEventListener("click", loadMore);
    listEl.querySelectorAll(".pkg-row-dl").forEach(function (a) {
      a.addEventListener("click", function (ev) { ev.stopPropagation(); });
    });
    listEl.querySelectorAll("[data-pkg-idx]").forEach(function (row) {
      row.addEventListener("keydown", function (ev) {
        if (ev.target === row && (ev.key === "Enter" || ev.key === " ")) { ev.preventDefault(); row.click(); }
      });
      row.addEventListener("click", function () {
        var idx = parseInt(row.getAttribute("data-pkg-idx"), 10);
        var item = curEntries[idx];
        if (!item) return;
        listEl.querySelectorAll(".pkg-row.active").forEach(function (el) { el.classList.remove("active"); });
        row.classList.add("active");
        if (item.is_dir || (item.is_archive && item.expanded)) {
          searchInput.value = "";
          loadTree(curRel, item.path);
          return;
        }
        var dl = item.download_url ? '<a class="btn btn-sm btn-primary" href="' + C.esc(item.download_url) + '" download>下载这个文件</a>' : "";
        if (item.in_lib) {
          startPreview();
          previewHeadEl.innerHTML = '<span class="semibold mono grow">' + C.esc(item.path) + '</span>' + dl;
          previewBodyEl.innerHTML = '<div class="banner" data-tone="primary"><p>lib 里的 jar 只列出，不往里展开。需要看里面的内容，请下载后打开。</p></div>';
          return;
        }
        if (item.not_expanded || item.blocked) {
          startPreview();
          previewHeadEl.innerHTML = '<span class="semibold mono grow">' + C.esc(item.path) + '</span><span class="pkg-badge pkg-badge-warn">这里没展开</span>' + dl;
          previewBodyEl.innerHTML = '<div class="banner" data-tone="pending"><p>' + C.esc(item.not_expanded_reason || "这里没展开：触发安全或嵌套层数限制") + '</p></div>';
          return;
        }
        loadPreview(item);
      });
    });
  }

  // resetPreview empties the right side and stops a frame still loading.
  function resetPreview() {
    startPreview();
    if (!previewBodyEl) return;
    previewHeadEl.innerHTML = '<span class="muted t13">选择左侧文件查看预览或下载</span>';
    previewBodyEl.innerHTML = '<div class="pkg-note">文本、PDF 和图片可以直接预览，其他文件可以单独下载。</div>';
  }

  function pollStatus(rel, signal) {
    clearInterval(statusTimer);
    statusTimer = setInterval(function () {
      getJSON("/api/pkg/status?path=" + encodeURIComponent(rel), signal).then(function (st) {
        if (signal.aborted) return;
        if (!st || st.state !== "building") {
          progressEl.hidden = true;
          clearInterval(statusTimer);
          return;
        }
        progressEl.hidden = false;
        progressTxt.textContent = st.message || "正在建立包内索引…";
        progressFill.style.width = (st.percent || 15) + "%";
      }, function () {
        if (!signal.aborted) clearInterval(statusTimer);
      });
    }, 350);
  }

  function getTree(offset, signal) {
    return getJSON("/api/pkg/tree?path=" + encodeURIComponent(curRel) + "&dir=" + encodeURIComponent(curDir) + "&offset=" + offset, signal);
  }

  function loadMore() {
    var btn = document.getElementById("pkg-more");
    btn.disabled = true;
    btn.textContent = "正在读取…";
    var signal = startList();
    getTree(curEntries.length, signal).then(function (resp) {
      if (signal.aborted) return;
      var top = listEl.scrollTop;
      renderRows(curEntries.concat(resp.entries || []), null, resp.total);
      listEl.scrollTop = top;
    }, function (err) {
      if (signal.aborted) return;
      btn.disabled = false;
      btn.textContent = "没有读到，点这里重试";
      btn.title = (err && err.message) || "";
    });
  }

  function showWarnings(list) {
    warnEl.hidden = !(list && list.length);
    warnEl.textContent = (list || []).join("；");
  }

  function loadTree(rel, dir) {
    curRel = rel;
    curDir = dir || "";
    titleEl.textContent = rel;
    titleEl.title = rel;
    renderCrumbs(curDir);
    listEl.innerHTML = '<div class="pkg-note">正在读取包内目录…</div>';
    var signal = startList();
    pollStatus(rel, signal);

    getTree(0, signal).then(function (resp) {
      if (signal.aborted) return;
      clearInterval(statusTimer);
      progressEl.hidden = true;
      showWarnings(resp.warnings);
      renderRows(resp.entries || [], null, resp.total);
    }, function (err) {
      if (signal.aborted) return;
      clearInterval(statusTimer);
      progressEl.hidden = true;
      listEl.innerHTML = '<div class="pkg-note is-err">' + C.esc((err && err.message) ? err.message : "读取包内目录失败") + '</div>';
    });
  }

  function runSearch(q) {
    listEl.innerHTML = '<div class="pkg-note">正在跨层搜索…</div>';
    warnEl.hidden = true;
    var signal = startList();
    pollStatus(curRel, signal);
    getJSON("/api/pkg/search?path=" + encodeURIComponent(curRel) + "&q=" + encodeURIComponent(q), signal).then(function (resp) {
      if (signal.aborted) return;
      clearInterval(statusTimer);
      progressEl.hidden = true;
      showWarnings(resp.warnings);
      renderRows(resp.hits || [], resp);
    }, function (err) {
      if (signal.aborted) return;
      clearInterval(statusTimer);
      progressEl.hidden = true;
      listEl.innerHTML = '<div class="pkg-note is-err">' + C.esc((err && err.message) ? err.message : "搜索失败") + '</div>';
    });
  }

  function loadPreview(item) {
    previewHeadEl.innerHTML = '<span class="semibold mono">' + C.esc(item.path) + '</span>';
    previewBodyEl.innerHTML = '<div class="muted t13" id="pkg-preview-wait" role="status">正在加载预览…</div>';

    var signal = startPreview();
    var rel = curRel;
    // Shown only when it takes long enough to be noticed.
    previewTimer = setInterval(function () {
      getJSON("/api/pkg/status?path=" + encodeURIComponent(rel) + "&inner=" + encodeURIComponent(item.path), signal).then(function (st) {
        var el = document.getElementById("pkg-preview-wait");
        if (el && !signal.aborted && st && st.state === "building" && st.message) el.textContent = st.message;
      }, function () { /* the preview request itself reports errors */ });
    }, 700);
    getJSON("/api/pkg/preview?path=" + encodeURIComponent(rel) + "&inner=" + encodeURIComponent(item.path), signal).then(function (pv) {
      if (signal.aborted) return;
      clearInterval(previewTimer);
      var actions = '';
      if (pv.download_url) {
        actions += '<a class="btn btn-sm btn-primary" href="' + C.esc(pv.download_url) + '">下载完整文件</a>';
      }
      if (pv.permalink) {
        actions += '<button type="button" class="btn btn-sm" id="pkg-copy-link">复制永久链接</button>';
      }
      var badges = '';
      if (pv.encoding) {
        badges += '<span class="pkg-badge pkg-badge-info">' + C.esc(pv.encoding) + '</span>';
      }
      if (pv.truncated) {
        badges += '<span class="pkg-badge pkg-badge-warn">仅预览前 2MB</span>';
      }
      previewHeadEl.innerHTML =
        '<span class="semibold mono grow">' + C.esc(pv.inner || item.path) + '</span>' +
        badges + actions;

      var copyBtn = document.getElementById("pkg-copy-link");
      if (copyBtn && pv.permalink) {
        copyBtn.addEventListener("click", function () {
          var full = window.location.origin + pv.permalink;
          C.copyText(full, copyBtn);
        });
      }

      if (!pv.previewable) {
        previewBodyEl.innerHTML = '<div class="banner" data-tone="primary"><p>' + C.esc(pv.reason || "暂不支持此文件类型预览，请下载查看") + '</p></div>';
        return;
      }
      if (pv.kind === "pdf") {
        previewBodyEl.innerHTML = '<iframe class="pkg-media-frame" src="' + C.esc(pv.inline_url + "&cid=" + cid) + '" title="' + C.esc(pv.name) + '"></iframe>';
        return;
      }
      if (pv.kind === "image") {
        previewBodyEl.innerHTML = '<img class="pkg-media-img" src="' + C.esc(pv.inline_url + "&cid=" + cid) + '" alt="' + C.esc(pv.name) + '">';
        return;
      }
      var banner = pv.truncated
        ? '<div class="banner" data-tone="pending" style="margin-bottom:10px"><p>文件较大（' + C.esc(fmtBytes(pv.total_bytes)) + '），仅预览前 2MB。如需完整内容请点击右上角「下载完整文件」。</p></div>'
        : '';
      previewBodyEl.innerHTML = banner + '<pre class="pkg-code">' + highlightText(pv.content || "", pv.language) + '</pre>';
    }, function (err) {
      if (signal.aborted) return;
      clearInterval(previewTimer);
      previewBodyEl.innerHTML = '<div class="banner" data-tone="danger"><p>' + C.esc((err && err.message) ? err.message : "预览失败") + '</p></div>';
    });
  }

  function openPackage(rel) {
    ensureModal();
    backdrop.hidden = false;
    searchInput.value = "";
    resetPreview();
    loadTree(rel, "");
  }

  function attachButtons() {
    var links = document.querySelectorAll('a[href^="/dl/"]');
    links.forEach(function (a) {
      var href = a.getAttribute("href") || "";
      var rel = decodeURIComponent(href.slice(4));
      if (!ARCHIVE_RE.test(rel)) return;
      var row = a.closest(".frow, tr");
      if (!row || row.querySelector(".pkg-open-btn")) return;
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "btn btn-sm btn-tinted pkg-open-btn";
      btn.textContent = "包内浏览";
      btn.addEventListener("click", function (ev) {
        ev.preventDefault();
        ev.stopPropagation();
        openPackage(rel);
      });
      var cell = row.querySelector(".ops, td:last-child") || a.parentNode;
      if (cell) cell.appendChild(btn);
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", attachButtons);
  } else {
    attachButtons();
  }
})();
