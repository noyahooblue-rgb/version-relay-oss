// DEPRECATED (redesign v2 batch 7): no longer loaded by any page; the page now
// runs web/static/dist/settings-access.js built from web/src/settings-access.
// Kept only because an Atlas-owned regression test still reads this file;
// delete once that test points at the new source.
(function () {
  var C = window.VRC || (window.VRC = {});
  var cfg = window.__VR_ACCESS__ || {};
  if (!cfg.isAdmin) return;

  var LABELS = {
    pkg_browse: { name: "包内浏览", desc: "网页逐层展开 zip / jar 目录，关闭后退回仅下载" },
    pkg_download: { name: "单文件下载", desc: "按包内路径单独下载单个文件并提供永久链接" },
    pkg_preview: { name: "文本与媒体预览", desc: "预览文本（GBK/UTF-8 自动识别，限前 2MB）、PDF 与图片" },
    pkg_search: { name: "包内搜索", desc: "跨层级检索包内文件名与类名" },
    diff: { name: "版本比对（预留）", desc: "第 3 批启用：文件级与目录级差异报告" },
    sql_list: { name: "SQL 变更清单（预留）", desc: "第 3 批启用：SQL / Mapper / Class 常量池变更汇总" }
  };

  var state = null;
  var savedSnapshot = null;

  var loadingEl = document.getElementById("access-loading");
  var listEl = document.getElementById("access-features-list");
  var cidrInput = document.getElementById("cidr-input");
  var cidrPreview = document.getElementById("cidr-live-preview");
  var cidrListEl = document.getElementById("cidr-list");
  var btnAdd = document.getElementById("btn-add-cidr");
  var btnSave = document.getElementById("btn-access-save");
  var btnReset = document.getElementById("btn-access-reset");
  var statusTxt = document.getElementById("access-status-txt");

  function parseIPv4CIDR(raw) {
    var s = (raw || "").trim();
    if (!s) return { valid: false, empty: true };
    var parts = s.split("/");
    if (parts.length > 2) return { valid: false, error: "格式不正确，请输入 IPv4 地址或 CIDR（如 203.0.113.0/24）" };
    var ipStr = parts[0];
    var octets = ipStr.split(".");
    if (octets.length !== 4) return { valid: false, error: "仅支持 IPv4 地址或网段" };
    var ipNum = 0;
    for (var i = 0; i < 4; i++) {
      if (!/^\d+$/.test(octets[i])) return { valid: false, error: "IPv4 地址段必须为数字" };
      var n = parseInt(octets[i], 10);
      if (n < 0 || n > 255) return { valid: false, error: "IPv4 地址段必须在 0–255 之间" };
      ipNum = ((ipNum << 8) | n) >>> 0;
    }
    var prefix = 32;
    if (parts.length === 2) {
      if (!/^\d+$/.test(parts[1])) return { valid: false, error: "前缀长度必须为数字" };
      prefix = parseInt(parts[1], 10);
      if (prefix < 0 || prefix > 32) return { valid: false, error: "IPv4 前缀长度必须在 0–32 之间" };
    }
    var mask = prefix === 0 ? 0 : (0xffffffff << (32 - prefix)) >>> 0;
    var start = (ipNum & mask) >>> 0;
    var end = (start | (~mask >>> 0)) >>> 0;
    var count = (end - start) + 1;
    function fmt(v) {
      return [(v >>> 24) & 255, (v >>> 16) & 255, (v >>> 8) & 255, v & 255].join(".");
    }
    var startIP = fmt(start);
    var endIP = fmt(end);
    var canonical = startIP + "/" + prefix;
    if (prefix < 16) {
      return {
        valid: false,
        canonical: canonical,
        startIP: startIP,
        endIP: endIP,
        count: count,
        error: "网段范围过宽（/" + prefix + " 覆盖 " + count.toLocaleString() + " 个地址），最宽只允许 /16（65,536 个地址）"
      };
    }
    return { valid: true, canonical: canonical, startIP: startIP, endIP: endIP, count: count, prefix: prefix };
  }

  function renderFeatures() {
    if (!state) return;
    loadingEl.hidden = true;
    listEl.hidden = false;
    var keys = Object.keys(LABELS);
    var html = "";
    keys.forEach(function (k) {
      var meta = LABELS[k];
      var enabled = !!(state.features && state.features[k]);
      var scope = (state.scopes && state.scopes[k]) || "login";
      html += '<div class="grow-row" style="gap:12px;align-items:center">' +
        '<div class="grow">' +
          '<div class="semibold">' + C.esc(meta.name) + '</div>' +
          '<div class="muted t13">' + C.esc(meta.desc) + '</div>' +
        '</div>' +
        '<label class="t13" style="display:inline-flex;align-items:center;gap:6px;cursor:pointer">' +
          '<input type="checkbox" data-feat-toggle="' + C.esc(k) + '"' + (enabled ? ' checked' : '') + '> 启用' +
        '</label>' +
        '<select class="input" style="width:auto;min-width:130px" data-feat-scope="' + C.esc(k) + '"' + (enabled ? '' : ' disabled') + '>' +
          '<option value="anonymous"' + (scope === "anonymous" ? ' selected' : '') + '>免登录</option>' +
          '<option value="login"' + (scope === "login" ? ' selected' : '') + '>需登录（含开发网段）</option>' +
        '</select>' +
      '</div>';
    });
    listEl.innerHTML = html;

    listEl.querySelectorAll("[data-feat-toggle]").forEach(function (el) {
      el.addEventListener("change", function () {
        var k = el.getAttribute("data-feat-toggle");
        state.features[k] = el.checked;
        var sel = listEl.querySelector('[data-feat-scope="' + k + '"]');
        if (sel) sel.disabled = !el.checked;
      });
    });
    listEl.querySelectorAll("[data-feat-scope]").forEach(function (el) {
      el.addEventListener("change", function () {
        var k = el.getAttribute("data-feat-scope");
        state.scopes[k] = el.value;
      });
    });
  }

  function renderCIDRs() {
    if (!state) return;
    var list = state.dev_cidrs || [];
    if (!list.length) {
      cidrListEl.innerHTML = '<div class="muted t13">尚未配置开发网段。</div>';
      return;
    }
    var html = "";
    list.forEach(function (c, idx) {
      var info = parseIPv4CIDR(c);
      var rangeTxt = info.valid ? (info.startIP + " – " + info.endIP + "（" + info.count.toLocaleString() + " 个地址）") : "";
      html += '<div class="grow-row" style="padding:8px 12px;border-radius:10px;background:var(--bg-card-sub);align-items:center;gap:10px">' +
        '<span class="mono semibold">' + C.esc(c) + '</span>' +
        '<span class="grow muted t13">' + C.esc(rangeTxt) + '</span>' +
        '<button type="button" class="btn btn-sm btn-ghost" data-del-cidr="' + idx + '">移除</button>' +
      '</div>';
    });
    cidrListEl.innerHTML = html;
    cidrListEl.querySelectorAll("[data-del-cidr]").forEach(function (btn) {
      btn.addEventListener("click", function () {
        var idx = parseInt(btn.getAttribute("data-del-cidr"), 10);
        state.dev_cidrs.splice(idx, 1);
        renderCIDRs();
      });
    });
  }

  function updateCIDRPreview() {
    var val = (cidrInput.value || "").trim();
    if (!val) {
      cidrPreview.textContent = "输入网段后实时显示覆盖范围；宽于 /16 将被拒绝。";
      cidrPreview.style.color = "";
      btnAdd.disabled = true;
      return;
    }
    var info = parseIPv4CIDR(val);
    if (!info.valid) {
      cidrPreview.textContent = "不可添加：" + info.error;
      cidrPreview.style.color = "var(--ink-danger)";
      btnAdd.disabled = true;
      return;
    }
    cidrPreview.textContent = "覆盖范围：" + info.canonical + "（" + info.startIP + " – " + info.endIP + "，共 " + info.count.toLocaleString() + " 个地址）";
    cidrPreview.style.color = "var(--ink-sealed)";
    btnAdd.disabled = false;
  }

  if (cidrInput) {
    cidrInput.addEventListener("input", updateCIDRPreview);
    updateCIDRPreview();
  }
  if (btnAdd) {
    btnAdd.addEventListener("click", function () {
      var info = parseIPv4CIDR(cidrInput.value);
      if (!info.valid) return;
      state.dev_cidrs = state.dev_cidrs || [];
      if (state.dev_cidrs.indexOf(info.canonical) === -1) {
        state.dev_cidrs.push(info.canonical);
      }
      cidrInput.value = "";
      updateCIDRPreview();
      renderCIDRs();
    });
  }
  if (btnReset) {
    btnReset.addEventListener("click", function () {
      if (!savedSnapshot) return;
      state = JSON.parse(JSON.stringify(savedSnapshot));
      renderFeatures();
      renderCIDRs();
      statusTxt.textContent = "已恢复上次保存的配置";
    });
  }
  if (btnSave) {
    btnSave.addEventListener("click", function () {
      if (!state) return;
      btnSave.disabled = true;
      statusTxt.textContent = "正在保存…";
      C.api("/api/admin/access/set", state).then(function (resp) {
        state = resp.policy;
        savedSnapshot = JSON.parse(JSON.stringify(state));
        renderFeatures();
        renderCIDRs();
        statusTxt.textContent = "配置已保存并生效";
        if (C.toast) C.toast("开放范围与功能开关已保存");
      }, function (err) {
        statusTxt.textContent = (err && err.message) ? err.message : "保存失败";
        if (C.toast) C.toast(statusTxt.textContent, { error: true });
      }).then(function () {
        btnSave.disabled = false;
      });
    });
  }

  C.api("/api/admin/access/get", {}).then(function (resp) {
    state = resp.policy;
    savedSnapshot = JSON.parse(JSON.stringify(state));
    renderFeatures();
    renderCIDRs();
  }, function (err) {
    loadingEl.textContent = (err && err.message) ? err.message : "加载配置失败";
  });
})();
