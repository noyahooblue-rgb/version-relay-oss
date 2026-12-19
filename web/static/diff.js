/* DEPRECATED (Redesign v2): /diff now loads /static/dist/diff.js
   (built from web/src/diff/main.tsx). This legacy file stays on disk only
   for pre-redesign static source tests (rc2/rc5/rc6). */
/* 0.9 Batch 3 (N9-05 / N9-06 / N9-07): Diff report & snapshot console script. */
(function () {
  "use strict";
  var root = document.getElementById("diff-app");
  if (!root) return;

  var C = window.VRC || (window.VRC = {});
  var esc = C.esc || function (s) { return String(s == null ? "" : s).replace(/[&<>"']/g, function (c) { return ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]; }); };

  var reportId = root.getAttribute("data-report-id") || "";
  var canSql = root.getAttribute("data-can-sql") === "1";
  var canManage = root.getAttribute("data-can-manage") === "1";
  var isAdmin = root.getAttribute("data-admin") === "1";
  var csrf = root.getAttribute("data-csrf") || "";
  var targetParam = "";
  try {
    targetParam = new URLSearchParams(window.location.search).get("target") || "";
  } catch (e) { targetParam = ""; }

  if (!canSql) {
    var sqlBtn = document.getElementById("tab-btn-sql");
    if (sqlBtn) sqlBtn.hidden = true;
  }
  if (canManage) {
    var upBox = document.getElementById("diff-upload-box");
    if (upBox) upBox.hidden = false;
  }
  if (isAdmin) {
    var admBox = document.getElementById("diff-admin-box");
    if (admBox) admBox.hidden = false;
  }

  function postJSON(url, body) {
    return window.fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
      body: JSON.stringify(body || {})
    }).then(function (r) {
      return r.json().then(function (d) {
        if (!r.ok) throw new Error((d && d.error) || ("请求失败 (" + r.status + ")"));
        return d;
      });
    });
  }

  // Tabs
  var tabs = root.querySelectorAll(".diff-tab");
  function switchTab(name) {
    tabs.forEach(function (b) {
      var on = b.getAttribute("data-tab") === name;
      b.classList.toggle("is-active", on);
      b.setAttribute("aria-selected", on ? "true" : "false");
    });
    ["files", "jars", "sql", "snapshots"].forEach(function (p) {
      var el = document.getElementById("panel-" + p);
      if (el) el.hidden = p !== name;
    });
  }
  tabs.forEach(function (b) {
    b.addEventListener("click", function () { switchTab(b.getAttribute("data-tab")); });
  });

  // rc5 §12.3: administrator retries a failed diff-data migration.
  // Bound once at load, independent of the space data (review P1-5a).
  var retryBtn = document.getElementById("diff-migrate-retry");
  if (retryBtn) {
    retryBtn.addEventListener("click", function () {
      if (retryBtn.disabled) return;
      retryBtn.disabled = true;
      C.api("/api/diff/migrate-retry", {}).then(function () {
        window.location.reload();
      }).catch(function (e) {
        retryBtn.disabled = false;
        C.toast((e && e.message) || "重试迁移失败", { error: true });
      });
    });
  }

  function renderSpace(sp) {
    if (!sp) return;
    var alertBox = document.getElementById("diff-retention-alert");
    var alertMsg = document.getElementById("diff-retention-msg");
    if (alertBox && alertMsg) {
      alertBox.hidden = !sp.retention_alert;
      alertMsg.textContent = sp.retention_alert_msg || "";
    }
    var stat = document.getElementById("diff-space-stat");
    if (stat) {
      var usedMB = (sp.used_bytes / (1024 * 1024)).toFixed(2);
      var maxGB = (sp.max_bytes / (1024 * 1024 * 1024)).toFixed(1);
      stat.textContent = "已用 " + usedMB + " MB / 上限 " + maxGB + " GB · 共 " + sp.snapshot_count + " 份快照（已上生产 " + sp.production_count + " 份；保留 " + (sp.keep_count || 0) + " 份，可回收 " + (sp.recyclable_count || 0) + " 份）";
    }
  }

  function renderLineDiff(lines) {
    if (!lines || !lines.length) return "";
    var html = '<div class="diff-lines">';
    // rc5 §6.2: changed hunks under "@@" headers, with line numbers.
    lines.forEach(function (l) {
      if (l.op === "@") {
        html += '<div class="diff-line is-hunk">' + esc(l.text) + "</div>";
        return;
      }
      var cls = l.op === "+" ? " is-add" : (l.op === "-" ? " is-del" : "");
      var no = l.op === "+" ? l.new_line : l.old_line;
      html += '<div class="diff-line' + cls + '"><span class="diff-ln">' + (no ? no : "") + "</span>" + esc(l.op + " " + l.text) + "</div>";
    });
    return html + "</div>";
  }

  function renderFileSection(title, badgeCls, badgeText, list) {
    var html = '<div class="card diff-group-card"><div class="diff-group-head"><h3>' + esc(title) + '（' + list.length + '）</h3><span class="diff-badge ' + badgeCls + '">' + esc(badgeText) + '</span></div>';
    if (!list.length) {
      return html + '<p class="muted t13">无此类变更</p></div>';
    }
    list.forEach(function (f) {
      var note = f.is_container ? ' <span class="diff-badge src">容器</span>' : "";
      if (f.decompiled) note += ' <span class="diff-badge src">反编译源码</span>';
      var big = f.line_diff_note ? '<p class="muted t13">' + esc(f.line_diff_note) + "</p>" : "";
      html += '<div class="diff-file-item"><div class="diff-file-row"><span class="diff-file-path">' + esc(f.path) + "</span>" + note + "</div>" + big + renderLineDiff(f.line_diff) + "</div>";
    });
    return html + "</div>";
  }

  // rc5 §4.3: SQL tab. Statements by identity key with type and module;
  // DDL folded apart; modules, unscanned and unparsable mappers listed;
  // the scope note at the bottom says what the list does not cover.
  var SQL_TYPE_NAMES = { query: "查询", insert: "新增", update: "更新", "delete": "删除", merge: "合并", procedure: "存储过程", ddl: "DDL", other: "其他" };
  var SQL_SCOPE_NOTE = "清单只含 mapper/sqlMap XML 中的语句；写在 Java 代码或注解里的 SQL、运行时生成的 SQL 不在清单内，请看文件级比对中的class 变化。";

  function sqlChangeRows(list) {
    var h = '<table class="diff-table"><thead><tr><th>变化</th><th>语句</th><th>类型</th><th>模块</th><th>变更前</th><th>变更后</th></tr></thead><tbody>';
    list.forEach(function (c) {
      var tb = c.change_type === "added" ? '<span class="diff-badge add">新增</span>' :
        (c.change_type === "deleted" ? '<span class="diff-badge del">删除</span>' : '<span class="diff-badge mod">修改</span>');
      var key = c.key || c.location || "";
      h += "<tr><td>" + tb + "</td>" +
        '<td class="mono">' + esc(key) + (c.dup_id ? ' <span class="diff-badge del">同一 mapper 内 id 重复</span>' : "") + "</td>" +
        '<td><span class="diff-badge src">' + esc(SQL_TYPE_NAMES[c.stmt_type] || c.stmt_type || "其他") + "</span></td>" +
        '<td class="mono">' + esc((c.modules || []).join("、")) + "</td>" +
        "<td>" + (c.before ? '<pre class="diff-sql-pre is-before">' + esc(c.before) + "</pre>" : "—") + "</td>" +
        "<td>" + (c.after ? '<pre class="diff-sql-pre is-after">' + esc(c.after) + "</pre>" : "—") + "</td></tr>";
    });
    return h + "</tbody></table>";
  }

  function renderSQLTab(rep, sqls) {
    var ddl = rep.sql_ddl_changes || [];
    var mods = rep.sql_modules || [];
    var unscanned = rep.sql_unscanned || [];
    var unparsable = rep.sql_unparsable || [];
    var h = "";
    if (rep.sql_legacy) {
      h += '<p class="msg info">基准版本按旧规则采集，且有 mapper 没有留存内容可重新提取，SQL 清单可能不全。</p>';
    }
    if (rep.sql_partial) {
      h += '<p class="msg info">部分包未扫描（见下方“未扫描”），SQL 清单可能不全。</p>';
    }
    if (sqls.length) {
      var groups = rep.sql_groups || [];
      if (groups.length) {
        h += '<p class="muted t13" style="margin:0 0 12px">涉及 DML 变更工程：<b>' + groups.length + '</b> 个，共 <b>' + sqls.length + '</b> 条 DML 语句</p>';
        groups.forEach(function (g) {
          var badges = [];
          if (g.added) badges.push('<span class="diff-badge add">+' + g.added + '</span>');
          if (g.modified) badges.push('<span class="diff-badge mod">~' + g.modified + '</span>');
          if (g.deleted) badges.push('<span class="diff-badge del">-' + g.deleted + '</span>');
          h += '<details open class="diff-sql-group" style="margin-bottom:12px"><summary class="mono" style="cursor:pointer;font-weight:600;padding:6px 0">' +
            esc(g.project) + ' ' + badges.join(' ') + '</summary>' + sqlChangeRows(g.changes || []) + '</details>';
        });
      } else {
        h += sqlChangeRows(sqls);
      }
    } else {
      h += '<div class="empty"><h3>无 SQL 变更</h3><p>已自动忽略仅改缩进、换行或关键字大小写的差异。</p></div>';
    }
    h += '<div class="diff-sql-more">';
    if (ddl.length) {
      h += "<details><summary>其他：DDL " + ddl.length + " 条</summary>" + sqlChangeRows(ddl) + "</details>";
    }
    if (mods.length) {
      h += '<details open><summary>涉及 SQL 的模块（' + mods.length + "）</summary><ul>" +
        mods.map(function (m) { return '<li class="mono">' + esc(m.name) + "：" + m.count + " 条语句</li>"; }).join("") + "</ul></details>";
    }
    if (unscanned.length) {
      h += "<details><summary>未扫描 " + unscanned.length + " 项</summary><ul>" +
        unscanned.map(function (u) { return '<li><span class="mono">' + esc(u.location) + "</span> " + esc(u.reason) + "</li>"; }).join("") + "</ul></details>";
    }
    if (unparsable.length) {
      h += "<details><summary>无法解析的 mapper " + unparsable.length + " 个</summary><ul>" +
        unparsable.map(function (u) { return '<li class="mono">' + esc(u) + "</li>"; }).join("") + "</ul></details>";
    }
    return h + '<p class="muted">' + esc(SQL_SCOPE_NOTE) + "</p></div>";
  }

  function renderReport(rep, sqlAllowed) {
    var card = document.getElementById("diff-summary-card");
    if (card) card.hidden = false;
    var pair = document.getElementById("diff-pair-title");
    if (pair) pair.textContent = rep.old_snapshot.version_name + " → " + rep.new_snapshot.version_name;
    var kindLbl = document.getElementById("diff-kind-label");
    if (kindLbl) {
      kindLbl.textContent = rep.kind === "formal_vs_feature" ? "正式版对比最新功能版（仅提示）" : (rep.kind === "manual" ? "手动比对报告" : "链上自动比对报告");
    }
    var added = rep.added || [], modified = rep.modified || [], deleted = rep.deleted || [];
    var sqls = rep.sql_changes || [];
    var kpis = '<span class="diff-kpi is-add">新增 ' + added.length + '</span>' +
      '<span class="diff-kpi is-mod">修改 ' + modified.length + '</span>' +
      '<span class="diff-kpi is-del">删除 ' + deleted.length + '</span>';
    if (sqlAllowed) {
      kpis += '<span class="diff-kpi' + (sqls.length > 0 ? " is-sql-hot" : "") + '">SQL 变化 ' + sqls.length + ' 条</span>';
    }
    document.getElementById("diff-kpis").innerHTML = kpis;
    document.getElementById("diff-conclusion").textContent = rep.summary_text || "";

    document.getElementById("diff-files-body").innerHTML =
      renderFileSection("新增文件", "add", "新增", added) +
      renderFileSection("修改文件", "mod", "修改", modified) +
      renderFileSection("删除文件", "del", "删除", deleted);

    // Third-party jars (rc6 B4: matched by artifact name + version)
    var jars = rep.third_party_jars || [];
    var jEl = document.getElementById("diff-jars-body");
    if (!jars.length) {
      jEl.innerHTML = '<div class="empty"><h3>无第三方 JAR 变更</h3></div>';
    } else {
      var jarBadge = {
        added: '<span class="diff-badge add">新增</span>',
        deleted: '<span class="diff-badge del">删除</span>',
        upgraded: '<span class="diff-badge add">升级</span>',
        downgraded: '<span class="diff-badge del">降级</span>',
        modified: '<span class="diff-badge mod">内容变化</span>'
      };
      var jh = '<table class="diff-table"><thead><tr><th>变化</th><th>组件名</th><th>版本变化</th><th>所属工程</th><th>包内路径</th></tr></thead><tbody>';
      jars.forEach(function (j) {
        var b = jarBadge[j.change_type] || '<span class="diff-badge mod">变化</span>';
        var ver = "—";
        if (j.old_version && j.new_version && j.old_version !== j.new_version) {
          ver = esc(j.old_version) + " → " + esc(j.new_version);
        } else if (j.new_version) {
          ver = esc(j.new_version);
        } else if (j.old_version) {
          ver = esc(j.old_version);
        }
        jh += "<tr><td>" + b + '</td><td class="mono">' + esc(j.artifact || j.name) + '</td><td class="mono">' + ver + '</td><td class="mono">' + esc(j.project || "—") + '</td><td class="mono">' + esc(j.path) + "</td></tr>";
      });
      jEl.innerHTML = jh + "</tbody></table>";
    }

    // SQL changes
    var sEl = document.getElementById("diff-sql-body");
    if (!sqlAllowed) {
      sEl.innerHTML = '<div class="empty"><h3>无权限查看 SQL 变更清单</h3></div>';
    } else {
      sEl.innerHTML = renderSQLTab(rep, sqls);
    }
  }

  function loadReport(id) {
    if (!id) return;
    C.getJSON("/api/diff/report?id=" + encodeURIComponent(id))
      .then(function (d) {
        renderSpace(d.space);
        renderReport(d.report, d.can_sql);
        var note = document.getElementById("diff-recycled-note");
        if (note) note.hidden = !d.snapshot_recycled;
        // rc6 B1: a 正式版本 has up to two conclusions (same batch /
        // earlier batch); switch between them at the top.
        var sw = document.getElementById("diff-line-switch");
        var lines = d.lines || [];
        if (sw) {
          sw.hidden = lines.length < 2;
          sw.innerHTML = lines.map(function (l) {
            var cur = l.report_id === id;
            return '<a class="btn btn-sm ' + (cur ? "btn-soft" : "btn-ghost") + '"' + (cur ? ' aria-current="page"' : "") +
              ' href="/diff/' + esc(l.report_id) + '">' + esc(l.label) + "</a>";
          }).join("");
        }
      })
      .catch(function (err) {
        document.getElementById("diff-files-body").innerHTML = '<div class="card empty"><h3>加载失败</h3><p>' + esc(err.message) + "</p></div>";
      });
  }

  function loadSnapshots() {
    C.getJSON("/api/diff/snapshots")
      .then(function (d) {
        renderSpace(d.space);
        var snaps = d.snapshots || [];
        var selOld = document.getElementById("sel-old-snap");
        var selNew = document.getElementById("sel-new-snap");
        var manualMsg = document.getElementById("diff-manual-msg");
        var cmpBtn = document.getElementById("btn-run-compare");
        if (selOld && selNew) {
          if (!snaps.length) {
            var emptyOpt = '<option value="">暂无可用快照（请先封版或上传旧包）</option>';
            selOld.innerHTML = emptyOpt;
            selNew.innerHTML = emptyOpt;
            if (cmpBtn) cmpBtn.disabled = true;
            if (manualMsg) manualMsg.textContent = "当前尚无快照，请先对类型层执行封版，或在下方上传旧包建立基线快照。";
          } else {
            // rc5 §3.2: one entry per version (the API lists current
            // snapshots only), grouped by batch / type / sub-version.
            var srcName = { seal: "封版", baseline_upload: "旧包基线", pre_delete: "删除前补拍", restore: "恢复后补拍" };
            var groups = {};
            var order = [];
            snaps.forEach(function (s, i) {
              var key = (s.batch || "未分批次") + " / " + (s.layer_type || "未分类型") + (s.sub_version ? " / " + s.sub_version : "");
              if (!groups[key]) { groups[key] = []; order.push(key); }
              groups[key].push(i);
            });
            var opts = order.map(function (key) {
              return '<optgroup label="' + esc(key) + '">' + groups[key].map(function (i) {
                var s = snaps[i];
                var day = s.created_at ? new Date(s.created_at * 1000).toISOString().slice(0, 10) : "";
                var label = (s.version_name || s.version_rel || "未命名版本") + "（" + (srcName[s.source] || s.source || "封版") + (day ? "·" + day : "") + "）" +
                  (s.unrecognized ? " [未识别版本]" : "") + (s.production ? " [已上生产]" : "");
                return '<option value="' + esc(s.id) + '">' + esc(label) + "</option>";
              }).join("") + "</optgroup>";
            }).join("");
            selOld.innerHTML = opts;
            selNew.innerHTML = opts;
            if (cmpBtn) cmpBtn.disabled = snaps.length < 2;
            if (snaps.length < 2 && manualMsg) {
              manualMsg.textContent = "当前仅有 1 份快照，请再封版一个版本或上传旧包后再发起比对。";
            } else if (manualMsg && !manualMsg.textContent) {
              manualMsg.textContent = "";
            }
            if (snaps.length >= 2) {
              var newSnap = snaps[0];
              if (targetParam) {
                for (var ti = 0; ti < snaps.length; ti++) {
                  if (snaps[ti].version_rel === targetParam || snaps[ti].version_name === targetParam) {
                    newSnap = snaps[ti];
                    break;
                  }
                }
              }
              selNew.value = newSnap.id;
              // "与…比对": the other side defaults to the target's own
              // default baseline (v1.6 rules), else a same sub-version one.
              var oldId = newSnap.default_baseline_id || "";
              if (!oldId) {
                for (var oi = 0; oi < snaps.length; oi++) {
                  if (snaps[oi].id !== newSnap.id && snaps[oi].sub_version && snaps[oi].sub_version === newSnap.sub_version) {
                    oldId = snaps[oi].id;
                    break;
                  }
                }
              }
              if (!oldId) oldId = (snaps[0].id === newSnap.id ? snaps[1] : snaps[0]).id;
              selOld.value = oldId;
            }
            // rc6 B1: only 正式版本 of one sub-version compare; options of
            // another sub-version are greyed out against the chosen new side.
            var byId = {};
            snaps.forEach(function (s) { byId[s.id] = s; });
            var subOf = function (s) { return [s.project, s.region, s.app, s.sub_version].join("|"); };
            var syncSub = function () {
              var ref = byId[selNew.value];
              Array.prototype.forEach.call(selOld.options, function (o) {
                var s = byId[o.value];
                o.disabled = !!(ref && s && (s.id === ref.id || subOf(s) !== subOf(ref)));
              });
              if (selOld.selectedOptions[0] && selOld.selectedOptions[0].disabled) {
                var ok = Array.prototype.filter.call(selOld.options, function (o) { return !o.disabled; })[0];
                selOld.value = ok ? ok.value : "";
              }
              if (cmpBtn) cmpBtn.disabled = !selOld.value || !selNew.value;
            };
            if (!selNew.dataset.subBound) {
              selNew.dataset.subBound = "1";
              selNew.addEventListener("change", function () { if (selNew.vrSyncSub) selNew.vrSyncSub(); });
            }
            selNew.vrSyncSub = syncSub; // re-bound on every reload (fresh list)
            syncSub();
          }
        }
        if (targetParam && !reportId) {
          switchTab("snapshots");
        }
        var listEl = document.getElementById("diff-snapshots-list");
        if (!snaps.length) {
          listEl.innerHTML = '<div class="empty"><h3>暂无快照</h3><p>封版版本层或上传旧包基线后会自动生成快照。</p></div>';
          return;
        }
        var h = '<table class="diff-table"><thead><tr><th>版本名</th><th>链 / 类型</th><th>文件数</th><th>来源</th><th>保留</th><th>状态</th><th>操作</th></tr></thead><tbody>';
        snaps.forEach(function (s) {
          var st = s.production ? '<span class="diff-badge prod">已上生产</span>' : '<span class="muted">普通</span>';
          var unrec = s.unrecognized ? ' <span class="diff-badge del">未识别版本</span>' : "";
          if (s.source_deleted_at) unrec += ' <span class="diff-badge del">源版本已删除</span>';
          var src = { baseline_upload: "旧包基线", pre_delete: "删除前补拍", restore: "恢复后补拍" }[s.source] || "封版";
          var ret = s.retain_state === "recyclable" ? '<span class="muted">可回收</span>' : '<span title="' + esc(s.retain_reason || "") + '">保留</span>';
          if (s.retain_reason) ret += '<div class="muted t13">' + esc(s.retain_reason) + "</div>";
          var act = "—";
          if (s.production) {
            act = isAdmin
              ? '<button type="button" class="btn btn-sm" data-prod-id="' + esc(s.id) + '" data-prod-next="0">撤销已上生产</button>'
              : '<span class="muted t12">仅系统管理员可撤销</span>';
          } else if (canManage) {
            act = '<button type="button" class="btn btn-sm" data-prod-id="' + esc(s.id) + '" data-prod-next="1">标为已上生产</button>';
          }
          h += '<tr><td class="mono">' + esc(s.version_name) + unrec + "</td><td>" + esc(s.chain_key || s.layer_type || "—") + "</td><td>" + s.file_count + "</td><td>" + src + "</td><td>" + ret + "</td><td>" + st + "</td><td>" + act + "</td></tr>";
        });
        listEl.innerHTML = h + "</tbody></table>";
        listEl.querySelectorAll("[data-prod-id]").forEach(function (btn) {
          btn.addEventListener("click", function () {
            postJSON("/api/diff/production", {
              snapshot_id: btn.getAttribute("data-prod-id"),
              production: btn.getAttribute("data-prod-next") === "1"
            }).then(loadSnapshots).catch(function (e) { alert(e.message); });
          });
        });
      })
      .catch(function (e) {
        C.toast((e && e.message) || "快照列表加载失败", { error: true });
      });
  }

  var btnCmp = document.getElementById("btn-run-compare");
  if (btnCmp) {
    btnCmp.addEventListener("click", function () {
      var oldId = document.getElementById("sel-old-snap").value;
      var newId = document.getElementById("sel-new-snap").value;
      var msg = document.getElementById("diff-manual-msg");
      msg.textContent = "正在比对…";
      postJSON("/api/diff/compare", { old_id: oldId, new_id: newId })
        .then(function (d) {
          msg.textContent = "比对完成";
          reportId = d.report_id;
          window.history.replaceState(null, "", "/diff/" + encodeURIComponent(reportId));
          renderReport(d.report, canSql);
          switchTab("files");
        })
        .catch(function (e) { msg.textContent = e.message; });
    });
  }

  var btnUp = document.getElementById("btn-upload-base");
  if (btnUp) {
    btnUp.addEventListener("click", function () {
      var rel = document.getElementById("inp-base-rel").value.trim();
      var fi = document.getElementById("inp-base-file").files[0];
      var msg = document.getElementById("diff-upload-msg");
      if (!rel || !fi) { msg.textContent = "请填写版本路径并选择 ZIP 文件"; return; }
      var fd = new FormData();
      fd.append("version_rel", rel);
      fd.append("file", fi);
      msg.textContent = "正在上传并建快照…";
      window.fetch("/api/diff/baseline-upload", { method: "POST", headers: { "X-CSRF-Token": csrf }, body: fd })
        .then(function (r) { return r.json().then(function (d) { if (!r.ok) throw new Error(d.error || "上传失败"); return d; }); })
        .then(function () { msg.textContent = "基线快照已创建"; loadSnapshots(); })
        .catch(function (e) { msg.textContent = e.message; });
    });
  }

  if (isAdmin) {
    postJSON("/api/admin/diff/config/get", {}).then(function (d) {
      if (d.config) {
        document.getElementById("inp-cfg-pattern").value = d.config.version_pattern || "";
        document.getElementById("inp-cfg-prefixes").value = (d.config.own_jar_prefixes || []).join(", ");
        document.getElementById("inp-cfg-grace").value = d.config.grace_days == null ? 7 : d.config.grace_days;
        document.getElementById("inp-cfg-sqlexcl").value = (d.config.sql_exclude_packages || []).join(", ");
        document.getElementById("inp-cfg-maxgb").value = Math.max(1, Math.round((d.config.max_space_bytes || 5368709120) / (1024 * 1024 * 1024)));
      }
      renderSpace(d.space);
    }).catch(function () {});

    var btnSave = document.getElementById("btn-save-diff-cfg");
    if (btnSave) {
      btnSave.addEventListener("click", function () {
        var msg = document.getElementById("diff-cfg-msg");
        var prefixes = document.getElementById("inp-cfg-prefixes").value.split(",").map(function (s) { return s.trim(); }).filter(Boolean);
        var maxGB = parseInt(document.getElementById("inp-cfg-maxgb").value, 10) || 5;
        var sqlExcl = document.getElementById("inp-cfg-sqlexcl").value.split(",").map(function (s) { return s.trim(); }).filter(Boolean);
        postJSON("/api/admin/diff/config/set", {
          version_pattern: document.getElementById("inp-cfg-pattern").value.trim(),
          own_jar_prefixes: prefixes,
          max_space_bytes: maxGB * 1024 * 1024 * 1024,
          sql_exclude_packages: sqlExcl,
          grace_days: (function (v) { return isNaN(v) ? 7 : Math.max(0, Math.min(365, v)); })(parseInt(document.getElementById("inp-cfg-grace").value, 10))
        }).then(function (d) {
          msg.textContent = "比对规则已保存";
          renderSpace(d.space);
        }).catch(function (e) { msg.textContent = e.message; });
      });
    }
  }

  loadSnapshots();
  if (reportId) {
    loadReport(reportId);
  } else {
    switchTab("snapshots");
  }
})();
