// Redesign v2 visual pass: 版本比对 (/diff, /diff/{id}).
//
// Follows docs/design-system.md:
// - Single unified workspace card (.df-main) housing the report summary strip,
//   clean underline tabs (文件差异 / 第三方 JAR / SQL 变更清单 / 快照与手动比对),
//   inline manual comparison bar (sole .btn-primary), and snapshot table.
// - Secondary tasks (上传旧包建立基线快照, 系统管理员比对规则) live in calm
//   collapsible .df-fold details cards below with .field .suffix units (GB / 天).
// - Zero hardcoded hex colors, zero inline styles, zero raw alert(), blank empty
//   cells, preserved rc5/rc6 SQL/hunk/sub-version filtering & migration retry.

import { render } from "preact";
import { useCallback, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { errorMessage, getJSON, isAuthError, postForm, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";
import { toast } from "../lib/vr";
import type {
  DiffCompareResp,
  DiffConfigResp,
  DiffFileEntry,
  DiffLine,
  DiffLineSwitch,
  DiffReport,
  DiffReportResp,
  DiffSnapshot,
  DiffSnapshotsResp,
  DiffSpace,
  DiffSqlChange,
} from "./types";

type TabName = "files" | "jars" | "sql" | "snapshots";

const SQL_TYPE_NAMES: Record<string, string> = {
  query: "查询",
  insert: "新增",
  update: "更新",
  delete: "删除",
  merge: "合并",
  procedure: "存储过程",
  ddl: "DDL",
  other: "其他",
};

const SQL_SCOPE_NOTE =
  "清单只含 mapper/sqlMap XML 中的语句；写在 Java 代码或注解里的 SQL、运行时生成的 SQL 不在清单内，请看文件级比对中的class 变化。";

const SRC_LABELS: Record<string, string> = {
  seal: "封版",
  baseline_upload: "旧包基线",
  pre_delete: "删除前补拍",
  restore: "恢复后补拍",
};

const JAR_BADGES: Record<string, readonly [string, string]> = {
  added: ["add", "新增"],
  deleted: ["del", "删除"],
  upgraded: ["add", "升级"],
  downgraded: ["del", "降级"],
  modified: ["mod", "内容变化"],
};

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname + window.location.search);
}

function subKeyOf(s: DiffSnapshot): string {
  return [s.project || "", s.region || "", s.app || "", s.sub_version || ""].join("|");
}

function formatSpaceStat(sp: DiffSpace | null): string {
  if (!sp) return "";
  const usedMB = (sp.used_bytes / (1024 * 1024)).toFixed(2);
  const maxGB = (sp.max_bytes / (1024 * 1024 * 1024)).toFixed(1);
  return `已用 ${usedMB} MB / 上限 ${maxGB} GB · 共 ${sp.snapshot_count} 份快照（已上生产 ${sp.production_count} 份；保留 ${sp.keep_count || 0} 份，可回收 ${sp.recyclable_count || 0} 份）`;
}

function LineDiffView({ lines }: { lines?: DiffLine[] | undefined }) {
  if (!lines || !lines.length) return null;
  return (
    <div class="df-lines">
      {lines.map((l, idx) => {
        if (l.op === "@") {
          return (
            <div class="df-line diff-line is-hunk" key={idx}>
              {l.text}
            </div>
          );
        }
        const cls = l.op === "+" ? " is-add" : l.op === "-" ? " is-del" : "";
        const no = l.op === "+" ? l.new_line : l.old_line;
        return (
          <div class={"df-line diff-line" + cls} key={idx}>
            <span class="df-ln">{no || ""}</span>
            {l.op + " " + l.text}
          </div>
        );
      })}
    </div>
  );
}

function FileGroup({
  title,
  tone,
  badge,
  list,
}: {
  title: string;
  tone: "add" | "mod" | "del";
  badge: string;
  list: DiffFileEntry[];
}) {
  return (
    <div class="df-group">
      <div class="df-group-head">
        <h3>
          {title}
          <span class="df-count">{list.length}</span>
        </h3>
        <span class={"df-badge is-" + tone}>{badge}</span>
      </div>
      {!list.length ? (
        <p class="muted t13 df-group-empty">无此类变更</p>
      ) : (
        <div class="df-file-list">
          {list.map((f, idx) => (
            <div class="df-file-item" key={f.path + idx}>
              <div class="df-file-row">
                <span class="df-file-path mono">{f.path}</span>
                {f.is_container && <span class="df-badge is-src">容器</span>}
                {f.decompiled && <span class="df-badge is-src">反编译源码</span>}
              </div>
              {f.line_diff_note && <p class="muted t12 df-note-line">{f.line_diff_note}</p>}
              <LineDiffView lines={f.line_diff} />
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

function SqlChangesTable({ list }: { list: DiffSqlChange[] }) {
  return (
    <div class="df-table-wrap">
      <table class="df-table">
        <thead>
          <tr>
            <th>变化</th>
            <th>语句</th>
            <th>类型</th>
            <th>模块</th>
            <th>变更前</th>
            <th>变更后</th>
          </tr>
        </thead>
        <tbody>
          {list.map((c, idx) => {
            const tone = c.change_type === "added" ? "add" : c.change_type === "deleted" ? "del" : "mod";
            const label = c.change_type === "added" ? "新增" : c.change_type === "deleted" ? "删除" : "修改";
            const key = c.key || c.location || "";
            return (
              <tr key={key + idx}>
                <td>
                  <span class={"df-badge is-" + tone}>{label}</span>
                </td>
                <td class="mono">
                  {key}
                  {c.dup_id && (
                    <>
                      {" "}
                      <span class="df-badge is-del">同一 mapper 内 id 重复</span>
                    </>
                  )}
                </td>
                <td>
                  <span class="df-badge is-src">
                    {SQL_TYPE_NAMES[c.stmt_type || ""] || c.stmt_type || "其他"}
                  </span>
                </td>
                <td class="mono">{(c.modules || []).join("、")}</td>
                <td>
                  {c.before ? <pre class="df-sql-pre is-before">{c.before}</pre> : ""}
                </td>
                <td>
                  {c.after ? <pre class="df-sql-pre is-after">{c.after}</pre> : ""}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

type AppProps = {
  initialReportId: string;
  canSql: boolean;
  canManage: boolean;
  isAdmin: boolean;
  csrf: string;
  targetParam: string;
};

function DiffApp(props: AppProps) {
  const [reportId, setReportId] = useState(props.initialReportId);
  const [tab, setTab] = useState<TabName>(props.initialReportId ? "files" : "snapshots");

  const [space, setSpace] = useState<DiffSpace | null>(null);
  const [report, setReport] = useState<DiffReport | null>(null);
  const [reportSqlAllowed, setReportSqlAllowed] = useState(props.canSql);
  const [recycled, setRecycled] = useState(false);
  const [lines, setLines] = useState<DiffLineSwitch[]>([]);
  const [reportLoading, setReportLoading] = useState(Boolean(props.initialReportId));
  const [reportErr, setReportErr] = useState("");
  const [authExpired, setAuthExpired] = useState(false);

  const [snapshots, setSnapshots] = useState<DiffSnapshot[]>([]);
  const [snapsLoading, setSnapsLoading] = useState(true);
  const [snapsErr, setSnapsErr] = useState("");
  const [oldSnapId, setOldSnapId] = useState("");
  const [newSnapId, setNewSnapId] = useState("");
  const [manualMsg, setManualMsg] = useState("");
  const [comparing, setComparing] = useState(false);
  const [prodBusyId, setProdBusyId] = useState("");

  // Baseline upload fold
  const [baseRel, setBaseRel] = useState("");
  const [baseFile, setBaseFile] = useState<File | null>(null);
  const [uploadBusy, setUploadBusy] = useState(false);
  const [uploadMsg, setUploadMsg] = useState<{ err?: boolean; text: string } | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  // Admin diff config fold
  const [cfgLoaded, setCfgLoaded] = useState(false);
  const [cfgLoadErr, setCfgLoadErr] = useState("");
  const [cfgPattern, setCfgPattern] = useState("");
  const [cfgPrefixes, setCfgPrefixes] = useState("");
  const [cfgMaxGB, setCfgMaxGB] = useState("");
  const [cfgGrace, setCfgGrace] = useState("");
  const [cfgSqlExcl, setCfgSqlExcl] = useState("");
  const [cfgBusy, setCfgBusy] = useState(false);
  const [cfgMsg, setCfgMsg] = useState<{ err?: boolean; text: string } | null>(null);

  // Sequence & ref-backed re-entry locks
  const reportSeqRef = useRef(0);
  const comparingRef = useRef(false);
  const prodBusyRef = useRef(false);
  const uploadBusyRef = useRef(false);
  const cfgBusyRef = useRef(false);

  const loadReport = useCallback(async (id: string) => {
    if (!id) return;
    const mine = ++reportSeqRef.current;
    setReportLoading(true);
    setReportErr("");
    try {
      const d = await getJSON<DiffReportResp>("/api/diff/report?id=" + encodeURIComponent(id));
      if (mine !== reportSeqRef.current) return;
      if (d.space) setSpace(d.space);
      setReport(d.report);
      setReportSqlAllowed(Boolean(d.can_sql));
      setRecycled(Boolean(d.snapshot_recycled));
      setLines(d.lines || []);
      setReportErr("");
    } catch (e) {
      if (mine !== reportSeqRef.current) return;
      if (isAuthError(e)) {
        setAuthExpired(true);
      } else {
        setReportErr(errorMessage(e) || "加载比对报告失败");
      }
    } finally {
      if (mine === reportSeqRef.current) {
        setReportLoading(false);
      }
    }
  }, []);

  const loadSnapshots = useCallback(async () => {
    setSnapsLoading(true);
    setSnapsErr("");
    try {
      const d = await getJSON<DiffSnapshotsResp>("/api/diff/snapshots");
      if (d.space) setSpace(d.space);
      const snaps = d.snapshots || [];
      setSnapshots(snaps);
      if (!snaps.length) {
        setNewSnapId("");
        setOldSnapId("");
        setManualMsg("当前尚无快照，请先对类型层执行封版，或在下方上传旧包建立基线快照。");
      } else if (snaps.length === 1) {
        setNewSnapId(snaps[0].id);
        setOldSnapId("");
        setManualMsg("当前仅有 1 份快照，请再封版一个版本或上传旧包后再发起比对。");
      } else {
        let pickNew = snaps[0];
        if (props.targetParam) {
          const hit = snaps.find(
            (s) => s.version_rel === props.targetParam || s.version_name === props.targetParam,
          );
          if (hit) pickNew = hit;
        }
        const subRef = subKeyOf(pickNew);
        let pickOld = pickNew.default_baseline_id || "";
        if (
          !pickOld ||
          pickOld === pickNew.id ||
          !snaps.some((s) => s.id === pickOld && subKeyOf(s) === subRef)
        ) {
          const sameSub = snaps.find((s) => s.id !== pickNew.id && subKeyOf(s) === subRef);
          pickOld = sameSub ? sameSub.id : "";
        }
        setNewSnapId(pickNew.id);
        setOldSnapId(pickOld);
        setManualMsg("");
      }
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        setSnapsErr("登录会话已失效，请重新登录后查看快照。");
      } else {
        const msg = errorMessage(e) || "快照列表加载失败";
        setSnapsErr(msg);
        toast(msg, { error: true });
      }
    } finally {
      setSnapsLoading(false);
    }
  }, [props.targetParam]);

  const loadAdminConfig = useCallback(async () => {
    if (!props.isAdmin) return;
    setCfgLoadErr("");
    try {
      const d = await postJSON<DiffConfigResp>("/api/admin/diff/config/get", props.csrf, {});
      if (d.config) {
        setCfgPattern(d.config.version_pattern || "");
        setCfgPrefixes((d.config.own_jar_prefixes || []).join(", "));
        setCfgGrace(String(d.config.grace_days == null ? 7 : d.config.grace_days));
        setCfgSqlExcl((d.config.sql_exclude_packages || []).join(", "));
        const gb = Math.max(
          1,
          Math.round((d.config.max_space_bytes || 5368709120) / (1024 * 1024 * 1024)),
        );
        setCfgMaxGB(String(gb));
      }
      if (d.space) setSpace(d.space);
      setCfgLoaded(true);
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        setCfgLoadErr("登录会话已失效，请重新登录后加载比对规则。");
      } else {
        setCfgLoadErr(errorMessage(e) || "比对规则加载失败，加载完成前暂不能保存。");
      }
    }
  }, [props.isAdmin, props.csrf]);

  useEffect(() => {
    void loadSnapshots();
    if (props.initialReportId) {
      void loadReport(props.initialReportId);
    } else if (props.targetParam) {
      setTab("snapshots");
    }
  }, [loadSnapshots, loadReport, props.initialReportId, props.targetParam]);

  useEffect(() => {
    void loadAdminConfig();
  }, [loadAdminConfig]);

  // Wire server-rendered migration retry button if present
  useEffect(() => {
    const retryBtn = document.getElementById("diff-migrate-retry") as HTMLButtonElement | null;
    if (!retryBtn) return;
    const onClick = () => {
      if (retryBtn.disabled) return;
      retryBtn.disabled = true;
      void postJSON("/api/diff/migrate-retry", props.csrf, {})
        .then(() => {
          window.location.reload();
        })
        .catch((e) => {
          retryBtn.disabled = false;
          toast(errorMessage(e) || "重试迁移失败", { error: true });
        });
    };
    retryBtn.addEventListener("click", onClick);
    return () => retryBtn.removeEventListener("click", onClick);
  }, [props.csrf]);

  const snapById = useMemo(() => {
    const m = new Map<string, DiffSnapshot>();
    snapshots.forEach((s) => m.set(s.id, s));
    return m;
  }, [snapshots]);

  const groupedSnaps = useMemo(() => {
    const map = new Map<string, DiffSnapshot[]>();
    snapshots.forEach((s) => {
      const key =
        (s.batch || "未分批次") +
        " / " +
        (s.layer_type || "未分类型") +
        (s.sub_version ? " / " + s.sub_version : "");
      const arr = map.get(key) || [];
      arr.push(s);
      map.set(key, arr);
    });
    return Array.from(map.entries());
  }, [snapshots]);

  const selectedNewSnap = snapById.get(newSnapId) || null;
  const isOldDisabled = useCallback(
    (s: DiffSnapshot): boolean => {
      if (!selectedNewSnap) return false;
      return s.id === selectedNewSnap.id || subKeyOf(s) !== subKeyOf(selectedNewSnap);
    },
    [selectedNewSnap],
  );

  const onChangeNewSnap = (nextNewId: string) => {
    setNewSnapId(nextNewId);
    const ref = snapById.get(nextNewId);
    if (!ref) return;
    const curOld = snapById.get(oldSnapId);
    if (!curOld || curOld.id === ref.id || subKeyOf(curOld) !== subKeyOf(ref)) {
      const firstValid = snapshots.find((s) => s.id !== ref.id && subKeyOf(s) === subKeyOf(ref));
      setOldSnapId(firstValid ? firstValid.id : "");
    }
  };

  const runCompare = async () => {
    if (!oldSnapId || !newSnapId || comparingRef.current) return;
    comparingRef.current = true;
    setComparing(true);
    setManualMsg("正在比对…");
    try {
      const d = await postJSON<DiffCompareResp>("/api/diff/compare", props.csrf, {
        old_id: oldSnapId,
        new_id: newSnapId,
      });
      ++reportSeqRef.current;
      setReportErr("");
      setReportLoading(false);
      setManualMsg("比对完成");
      setReportId(d.report_id);
      window.history.replaceState(null, "", "/diff/" + encodeURIComponent(d.report_id));
      setReport(d.report);
      setReportSqlAllowed(props.canSql);
      setLines([]);
      setRecycled(false);
      setTab("files");
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        setManualMsg("");
      } else {
        setManualMsg(errorMessage(e) || "比对失败");
      }
    } finally {
      comparingRef.current = false;
      setComparing(false);
    }
  };

  const toggleProduction = async (s: DiffSnapshot, nextProd: boolean) => {
    if (prodBusyRef.current) return;
    prodBusyRef.current = true;
    setProdBusyId(s.id);
    try {
      await postJSON("/api/diff/production", props.csrf, {
        snapshot_id: s.id,
        production: nextProd,
      });
      toast(nextProd ? "已标为已上生产" : "已撤销已上生产标记");
      await loadSnapshots();
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      else toast(errorMessage(e) || "操作失败", { error: true });
    } finally {
      prodBusyRef.current = false;
      setProdBusyId("");
    }
  };

  const handleUploadBaseline = async (ev: Event) => {
    ev.preventDefault();
    if (uploadBusyRef.current) return;
    const rel = baseRel.trim();
    if (!rel || !baseFile) {
      setUploadMsg({ err: true, text: "请填写版本路径并选择 ZIP 文件。" });
      return;
    }
    uploadBusyRef.current = true;
    setUploadBusy(true);
    setUploadMsg({ text: "正在上传并建快照…" });
    try {
      const fd = new FormData();
      fd.append("version_rel", rel);
      fd.append("file", baseFile);
      await postForm<unknown>("/api/diff/baseline-upload", props.csrf, fd);
      setUploadMsg({ text: "基线快照已创建" });
      setBaseRel("");
      setBaseFile(null);
      if (fileInputRef.current) fileInputRef.current.value = "";
      toast("基线快照已创建");
      await loadSnapshots();
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        setUploadMsg(null);
      } else {
        setUploadMsg({ err: true, text: errorMessage(e) || "上传失败" });
      }
    } finally {
      uploadBusyRef.current = false;
      setUploadBusy(false);
    }
  };

  const handleSaveConfig = async (ev: Event) => {
    ev.preventDefault();
    if (!cfgLoaded || cfgBusyRef.current) return;
    cfgBusyRef.current = true;
    setCfgBusy(true);
    setCfgMsg(null);
    const prefixes = cfgPrefixes
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    const maxGB = Math.max(1, parseInt(cfgMaxGB, 10) || 5);
    const parsedGrace = parseInt(cfgGrace, 10);
    const graceDays = Number.isNaN(parsedGrace) ? 7 : Math.max(0, Math.min(365, parsedGrace));
    const sqlExcl = cfgSqlExcl
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    try {
      const d = await postJSON<DiffConfigResp>("/api/admin/diff/config/set", props.csrf, {
        version_pattern: cfgPattern.trim(),
        own_jar_prefixes: prefixes,
        max_space_bytes: maxGB * 1024 * 1024 * 1024,
        sql_exclude_packages: sqlExcl,
        grace_days: graceDays,
      });
      if (d.space) setSpace(d.space);
      setCfgMsg({ text: "比对规则已保存" });
      toast("比对规则已保存");
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      else setCfgMsg({ err: true, text: errorMessage(e) || "保存失败" });
    } finally {
      cfgBusyRef.current = false;
      setCfgBusy(false);
    }
  };

  const added = report?.added || [];
  const modified = report?.modified || [];
  const deleted = report?.deleted || [];
  const jars = report?.third_party_jars || [];
  const sqls = report?.sql_changes || [];
  const filesTotal = added.length + modified.length + deleted.length;
  const spaceLine = formatSpaceStat(space);

  const optionLabel = (s: DiffSnapshot) => {
    const day = s.created_at ? new Date(s.created_at * 1000).toISOString().slice(0, 10) : "";
    const src = SRC_LABELS[s.source || ""] || s.source || "封版";
    return (
      (s.version_name || s.version_rel || "未命名版本") +
      `（${src}${day ? "·" + day : ""}）` +
      (s.unrecognized ? " [未识别版本]" : "") +
      (s.production ? " [已上生产]" : "")
    );
  };

  return (
    <div>
      {space?.retention_alert && (
        <div class="banner section" data-tone="danger" id="diff-retention-alert" role="alert">
          <Icon name="alert" />
          <p class="grow" id="diff-retention-msg">
            {space.retention_alert_msg}
          </p>
        </div>
      )}

      {authExpired && (
        <div class="banner section" data-tone="danger" role="alert">
          <Icon name="lock" />
          <p class="grow">登录会话已失效，请重新登录后继续查看或执行比对。</p>
          <a class="btn btn-primary btn-sm" href={loginHref()}>
            重新登录
          </a>
        </div>
      )}

      <section class="card df-main" aria-label="版本比对工作区">
        {report && (
          <div class="df-summary" id="diff-summary-card">
            {recycled && (
              <p class="msg info df-recycled" id="diff-recycled-note">
                快照已回收，不能再发起新比对；本报告内容不受影响。
              </p>
            )}
            <div class="df-summary-row">
              <div class="df-summary-left">
                <span class="df-eyebrow" id="diff-kind-label">
                  {report.kind === "formal_vs_feature"
                    ? "正式版对比最新功能版（仅提示）"
                    : report.kind === "manual"
                      ? "手动比对报告"
                      : "链上自动比对报告"}
                </span>
                <h2 class="df-pair-title" id="diff-pair-title">
                  {report.old_snapshot.version_name} → {report.new_snapshot.version_name}
                </h2>
                {lines.length >= 2 && (
                  <nav class="seg df-line-switch" id="diff-line-switch" aria-label="切换比对结论">
                    {lines.map((l) => {
                      const cur = l.report_id === reportId;
                      return (
                        <a
                          key={l.report_id}
                          class={"df-line-link" + (cur ? " is-cur" : "")}
                          aria-current={cur ? "page" : undefined}
                          href={"/diff/" + encodeURIComponent(l.report_id)}
                        >
                          {l.label}
                        </a>
                      );
                    })}
                  </nav>
                )}
              </div>
              <div class="df-kpis" id="diff-kpis">
                <span class="df-kpi is-add">新增 {added.length}</span>
                <span class="df-kpi is-mod">修改 {modified.length}</span>
                <span class="df-kpi is-del">删除 {deleted.length}</span>
                {reportSqlAllowed && (
                  <span class={"df-kpi" + (sqls.length > 0 ? " is-sql-hot" : "")}>
                    SQL 变化 {sqls.length} 条
                  </span>
                )}
              </div>
            </div>
            {report.summary_text && (
              <p class="df-conclusion" id="diff-conclusion">
                {report.summary_text}
              </p>
            )}
          </div>
        )}

        <div class="df-tabs-bar">
          <div class="df-tabs" role="tablist" aria-label="比对视图">
            <button
              type="button"
              role="tab"
              class={"df-tab" + (tab === "files" ? " is-active" : "")}
              aria-selected={tab === "files" ? "true" : "false"}
              onClick={() => setTab("files")}
            >
              文件差异
              {report && <span class="df-tab-num">{filesTotal}</span>}
            </button>
            <button
              type="button"
              role="tab"
              class={"df-tab" + (tab === "jars" ? " is-active" : "")}
              aria-selected={tab === "jars" ? "true" : "false"}
              onClick={() => setTab("jars")}
            >
              第三方 JAR
              {report && <span class="df-tab-num">{jars.length}</span>}
            </button>
            {props.canSql && (
              <button
                type="button"
                role="tab"
                id="tab-btn-sql"
                class={"df-tab" + (tab === "sql" ? " is-active" : "")}
                aria-selected={tab === "sql" ? "true" : "false"}
                onClick={() => setTab("sql")}
              >
                SQL 变更清单
                {report && <span class="df-tab-num">{sqls.length}</span>}
              </button>
            )}
            <button
              type="button"
              role="tab"
              class={"df-tab" + (tab === "snapshots" ? " is-active" : "")}
              aria-selected={tab === "snapshots" ? "true" : "false"}
              onClick={() => setTab("snapshots")}
            >
              快照与手动比对
              {!snapsLoading && <span class="df-tab-num">{snapshots.length}</span>}
            </button>
          </div>
        </div>

        {/* Panel: Files */}
        {tab === "files" && (
          <div class="df-panel" id="panel-files" role="tabpanel">
            {reportLoading ? (
              <div class="df-empty muted t13">正在加载比对报告…</div>
            ) : reportErr ? (
              <div class="df-empty">
                <div class="df-empty-ic">
                  <Icon name="alert" />
                </div>
                <h3>加载失败</h3>
                <p class="muted t13">{reportErr}</p>
              </div>
            ) : !report ? (
              <div class="df-empty">
                <div class="df-empty-ic">
                  <Icon name="diff" />
                </div>
                <h3>请选择一份比对报告</h3>
                <p class="muted t13">
                  从版本卡片点入，或在「快照与手动比对」中任选两份快照发起比对。
                </p>
                <button
                  type="button"
                  class="btn btn-tinted btn-sm"
                  onClick={() => setTab("snapshots")}
                >
                  前往快照与手动比对
                </button>
              </div>
            ) : (
              <div class="df-groups" id="diff-files-body">
                <FileGroup title="新增文件" tone="add" badge="新增" list={added} />
                <FileGroup title="修改文件" tone="mod" badge="修改" list={modified} />
                <FileGroup title="删除文件" tone="del" badge="删除" list={deleted} />
              </div>
            )}
          </div>
        )}

        {/* Panel: Third-party JARs */}
        {tab === "jars" && (
          <div class="df-panel" id="panel-jars" role="tabpanel">
            {!report ? (
              <div class="df-empty">
                <h3>尚未选择比对报告</h3>
                <p class="muted t13">先在「快照与手动比对」中生成或打开一份比对报告。</p>
              </div>
            ) : !jars.length ? (
              <div class="df-empty">
                <h3>无第三方 JAR 变更</h3>
              </div>
            ) : (
              <div class="df-table-wrap" id="diff-jars-body">
                <table class="df-table">
                  <thead>
                    <tr>
                      <th>变化</th>
                      <th>组件名</th>
                      <th>版本变化</th>
                      <th>所属工程</th>
                      <th>包内路径</th>
                    </tr>
                  </thead>
                  <tbody>
                    {jars.map((j, idx) => {
                      const [tone, lbl] = JAR_BADGES[j.change_type || ""] || ["mod", "变化"];
                      const ver =
                        j.old_version && j.new_version && j.old_version !== j.new_version
                          ? `${j.old_version} → ${j.new_version}`
                          : j.new_version || j.old_version || "";
                      return (
                        <tr key={(j.path || j.name || "") + idx}>
                          <td>
                            <span class={"df-badge is-" + tone}>{lbl}</span>
                          </td>
                          <td class="mono">{j.artifact || j.name || ""}</td>
                          <td class="mono">{ver}</td>
                          <td class="mono">{j.project || ""}</td>
                          <td class="mono">{j.path || ""}</td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}

        {/* Panel: SQL changes */}
        {tab === "sql" && (
          <div class="df-panel" id="panel-sql" role="tabpanel">
            {!reportSqlAllowed ? (
              <div class="df-empty">
                <h3>无权限查看 SQL 变更清单</h3>
              </div>
            ) : !report ? (
              <div class="df-empty">
                <h3>尚未选择比对报告</h3>
                <p class="muted t13">先在「快照与手动比对」中生成或打开一份比对报告。</p>
              </div>
            ) : (
              <div class="df-sql-wrap" id="diff-sql-body">
                {report.sql_legacy && (
                  <p class="msg info">
                    基准版本按旧规则采集，且有 mapper 没有留存内容可重新提取，SQL 清单可能不全。
                  </p>
                )}
                {report.sql_partial && (
                  <p class="msg info">部分包未扫描（见下方“未扫描”），SQL 清单可能不全。</p>
                )}

                {sqls.length > 0 ? (
                  report.sql_groups && report.sql_groups.length > 0 ? (
                    <div class="df-sql-groups">
                      <p class="muted t13 df-sql-stat">
                        涉及 DML 变更工程：<b>{report.sql_groups.length}</b> 个，共{" "}
                        <b>{sqls.length}</b> 条 DML 语句
                      </p>
                      {report.sql_groups.map((g) => (
                        <details open class="df-sql-group" key={g.project}>
                          <summary class="mono df-sql-group-sum">
                            <span>{g.project}</span>
                            <span class="df-sql-group-badges">
                              {Boolean(g.added) && (
                                <span class="df-badge is-add">+{g.added}</span>
                              )}
                              {Boolean(g.modified) && (
                                <span class="df-badge is-mod">~{g.modified}</span>
                              )}
                              {Boolean(g.deleted) && (
                                <span class="df-badge is-del">-{g.deleted}</span>
                              )}
                            </span>
                          </summary>
                          <SqlChangesTable list={g.changes || []} />
                        </details>
                      ))}
                    </div>
                  ) : (
                    <SqlChangesTable list={sqls} />
                  )
                ) : (
                  <div class="df-empty">
                    <h3>无 SQL 变更</h3>
                    <p class="muted t13">已自动忽略仅改缩进、换行或关键字大小写的差异。</p>
                  </div>
                )}

                <div class="df-sql-more">
                  {report.sql_ddl_changes && report.sql_ddl_changes.length > 0 && (
                    <details>
                      <summary>其他：DDL {report.sql_ddl_changes.length} 条</summary>
                      <SqlChangesTable list={report.sql_ddl_changes} />
                    </details>
                  )}
                  {report.sql_modules && report.sql_modules.length > 0 && (
                    <details open>
                      <summary>涉及 SQL 的模块（{report.sql_modules.length}）</summary>
                      <ul>
                        {report.sql_modules.map((m) => (
                          <li class="mono" key={m.name}>
                            {m.name}：{m.count} 条语句
                          </li>
                        ))}
                      </ul>
                    </details>
                  )}
                  {report.sql_unscanned && report.sql_unscanned.length > 0 && (
                    <details>
                      <summary>未扫描 {report.sql_unscanned.length} 项</summary>
                      <ul>
                        {report.sql_unscanned.map((u, idx) => (
                          <li key={u.location + idx}>
                            <span class="mono">{u.location}</span> {u.reason}
                          </li>
                        ))}
                      </ul>
                    </details>
                  )}
                  {report.sql_unparsable && report.sql_unparsable.length > 0 && (
                    <details>
                      <summary>无法解析的 mapper {report.sql_unparsable.length} 个</summary>
                      <ul>
                        {report.sql_unparsable.map((u) => (
                          <li class="mono" key={u}>
                            {u}
                          </li>
                        ))}
                      </ul>
                    </details>
                  )}
                  <p class="muted t12 df-scope-note">{SQL_SCOPE_NOTE}</p>
                </div>
              </div>
            )}
          </div>
        )}

        {/* Panel: Snapshots & Manual Compare */}
        {tab === "snapshots" && (
          <div class="df-panel" id="panel-snapshots" role="tabpanel">
            <div class="df-compare-bar" id="diff-manual-box">
              <div class="df-compare-grid">
                <label class="lf">
                  基准快照（旧）
                  <span class="field df-select-field">
                    <select
                      id="sel-old-snap"
                      value={oldSnapId}
                      disabled={snapshots.length < 2}
                      onChange={(e) => setOldSnapId((e.currentTarget as HTMLSelectElement).value)}
                    >
                      {!snapshots.length ? (
                        <option value="">暂无可用快照（请先封版或上传旧包）</option>
                      ) : (
                        <>
                          {!oldSnapId && <option value="">请选择同子版本基准快照…</option>}
                          {groupedSnaps.map(([groupKey, list]) => (
                            <optgroup label={groupKey} key={groupKey}>
                              {list.map((s) => (
                                <option value={s.id} disabled={isOldDisabled(s)} key={s.id}>
                                  {optionLabel(s)}
                                </option>
                              ))}
                            </optgroup>
                          ))}
                        </>
                      )}
                    </select>
                  </span>
                </label>

                <label class="lf">
                  目标快照（新）
                  <span class="field df-select-field">
                    <select
                      id="sel-new-snap"
                      value={newSnapId}
                      disabled={!snapshots.length}
                      onChange={(e) =>
                        onChangeNewSnap((e.currentTarget as HTMLSelectElement).value)
                      }
                    >
                      {!snapshots.length ? (
                        <option value="">暂无可用快照（请先封版或上传旧包）</option>
                      ) : (
                        groupedSnaps.map(([groupKey, list]) => (
                          <optgroup label={groupKey} key={groupKey}>
                            {list.map((s) => (
                              <option value={s.id} key={s.id}>
                                {optionLabel(s)}
                              </option>
                            ))}
                          </optgroup>
                        ))
                      )}
                    </select>
                  </span>
                </label>

                <button
                  type="button"
                  class={"btn df-compare-btn " + (authExpired ? "" : "btn-primary")}
                  id="btn-run-compare"
                  disabled={comparing || !oldSnapId || !newSnapId}
                  onClick={() => void runCompare()}
                >
                  <Icon name="diff" />
                  {comparing ? "比对中…" : "开始比对"}
                </button>
              </div>
              {manualMsg && (
                <p class="muted t12 df-manual-msg" id="diff-manual-msg" aria-live="polite">
                  {manualMsg}
                </p>
              )}
            </div>

            <div class="df-list-head">
              <h3>已保存快照</h3>
              {spaceLine && (
                <span class="muted t12 df-space-stat" id="diff-space-stat">
                  {spaceLine}
                </span>
              )}
            </div>

            <div id="diff-snapshots-list">
              {snapsLoading ? (
                <div class="df-empty muted t13">正在加载快照列表…</div>
              ) : snapsErr ? (
                <div class="df-empty" role="alert">
                  <div class="df-empty-ic">
                    <Icon name="alert" />
                  </div>
                  <h3>加载快照失败</h3>
                  <p class="muted t13">{snapsErr}</p>
                  {!authExpired && (
                    <button
                      type="button"
                      class="btn btn-tinted btn-sm"
                      onClick={() => void loadSnapshots()}
                    >
                      重试
                    </button>
                  )}
                </div>
              ) : !snapshots.length ? (
                <div class="df-empty">
                  <div class="df-empty-ic">
                    <Icon name="inbox" />
                  </div>
                  <h3>暂无快照</h3>
                  <p class="muted t13">封版版本层或上传旧包基线后会自动生成快照。</p>
                </div>
              ) : (
                <div class="df-table-wrap">
                  <table class="df-table df-snap-table">
                    <thead>
                      <tr>
                        <th>版本名</th>
                        <th>链 / 类型</th>
                        <th class="df-col-num">文件数</th>
                        <th>来源</th>
                        <th>保留</th>
                        <th>状态</th>
                        <th class="df-col-ops">操作</th>
                      </tr>
                    </thead>
                    <tbody>
                      {snapshots.map((s) => (
                        <tr key={s.id}>
                          <td>
                            <div class="df-snap-name">
                              <span class="mono">{s.version_name}</span>
                              {s.unrecognized && (
                                <span class="df-badge is-del">未识别版本</span>
                              )}
                              {Boolean(s.source_deleted_at) && (
                                <span class="df-badge is-del">源版本已删除</span>
                              )}
                            </div>
                          </td>
                          <td>{s.chain_key || s.layer_type || ""}</td>
                          <td class="df-col-num mono-num">{s.file_count}</td>
                          <td>{SRC_LABELS[s.source || ""] || "封版"}</td>
                          <td>
                            <div class="df-retain" title={s.retain_reason || undefined}>
                              <span class={s.retain_state === "recyclable" ? "muted" : ""}>
                                {s.retain_state === "recyclable" ? "可回收" : "保留"}
                              </span>
                              {s.retain_reason && (
                                <span class="muted t12">{s.retain_reason}</span>
                              )}
                            </div>
                          </td>
                          <td>
                            {s.production ? (
                              <span class="df-badge is-prod">已上生产</span>
                            ) : (
                              <span class="muted">普通</span>
                            )}
                          </td>
                          <td class="df-col-ops">
                            {s.production ? (
                              props.isAdmin ? (
                                <button
                                  type="button"
                                  class="btn btn-sm btn-ghost"
                                  disabled={prodBusyId === s.id}
                                  onClick={() => void toggleProduction(s, false)}
                                >
                                  撤销已上生产
                                </button>
                              ) : (
                                <span class="muted t12">仅系统管理员可撤销</span>
                              )
                            ) : props.canManage ? (
                              <button
                                type="button"
                                class="btn btn-sm btn-tinted"
                                disabled={prodBusyId === s.id}
                                onClick={() => void toggleProduction(s, true)}
                              >
                                标为已上生产
                              </button>
                            ) : (
                              ""
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          </div>
        )}
      </section>

      {tab === "snapshots" && props.canManage && (
        <details class="card section df-fold" id="diff-upload-box">
          <summary>
            <span class="df-fold-title">
              <Icon name="upload" />
              <span>上传旧包建立基线快照</span>
              <span class="muted t12">仅生成去重比对快照，不写入在线版本目录</span>
            </span>
            <Icon name="chevron" class="df-fold-chev" />
          </summary>
          <form class="df-fold-body" onSubmit={handleUploadBaseline}>
            <div class="df-upload-grid">
              <label class="lf">
                版本路径（项目/批次/类型/版本名）
                <span class="field">
                  <input
                    type="text"
                    id="inp-base-rel"
                    class="sans"
                    value={baseRel}
                    placeholder="DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.10"
                    onInput={(e) => setBaseRel((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>
              <label class="lf">
                旧包 ZIP
                <span class="file-pick df-file-field">
                  <input
                    ref={fileInputRef}
                    type="file"
                    id="inp-base-file"
                    accept=".zip"
                    onChange={(e) => {
                      const files = (e.currentTarget as HTMLInputElement).files;
                      setBaseFile(files && files[0] ? files[0] : null);
                    }}
                  />
                  <span class="btn">选择文件</span>
                  <span class="nm">{baseFile ? baseFile.name : "还没有选择"}</span>
                </span>
              </label>
              <button
                type="submit"
                class="btn btn-tinted df-fold-btn"
                id="btn-upload-base"
                disabled={uploadBusy}
              >
                {uploadBusy ? "上传中…" : "上传建基线"}
              </button>
            </div>
            {uploadMsg && (
              <p
                class={"msg " + (uploadMsg.err ? "err" : "info")}
                id="diff-upload-msg"
                aria-live="polite"
              >
                {uploadMsg.text}
              </p>
            )}
          </form>
        </details>
      )}

      {tab === "snapshots" && props.isAdmin && (
        <details class="card section df-fold" id="diff-admin-box">
          <summary>
            <span class="df-fold-title">
              <Icon name="shield" />
              <span>比对规则与快照空间上限</span>
              <span class="muted t12">系统管理员配置</span>
            </span>
            <Icon name="chevron" class="df-fold-chev" />
          </summary>
          <form class="df-fold-body" onSubmit={handleSaveConfig}>
            {cfgLoadErr && (
              <div class="df-cfg-err" role="alert">
                <span class="msg err">{cfgLoadErr}</span>
                {!authExpired && (
                  <button
                    type="button"
                    class="btn btn-sm btn-ghost"
                    onClick={() => void loadAdminConfig()}
                  >
                    重新加载
                  </button>
                )}
              </div>
            )}
            <label class="lf">
              版本名解析正则（只解析不校验，未匹配标「未识别版本」）
              <span class="field">
                <input
                  type="text"
                  id="inp-cfg-pattern"
                  class="mono"
                  value={cfgPattern}
                  onInput={(e) => setCfgPattern((e.currentTarget as HTMLInputElement).value)}
                />
              </span>
            </label>
            <div class="df-cfg-grid">
              <label class="lf">
                自研 JAR 前缀（逗号分隔）
                <span class="field">
                  <input
                    type="text"
                    id="inp-cfg-prefixes"
                    class="mono"
                    value={cfgPrefixes}
                    placeholder="demo-"
                    onInput={(e) => setCfgPrefixes((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>
              <label class="lf">
                快照空间上限
                <span class="field">
                  <input
                    type="number"
                    id="inp-cfg-maxgb"
                    min={1}
                    step={1}
                    value={cfgMaxGB}
                    onInput={(e) => setCfgMaxGB((e.currentTarget as HTMLInputElement).value)}
                  />
                  <span class="suffix">GB</span>
                </span>
              </label>
              <label class="lf">
                可回收宽限
                <span class="field">
                  <input
                    type="number"
                    id="inp-cfg-grace"
                    min={0}
                    max={365}
                    step={1}
                    value={cfgGrace}
                    onInput={(e) => setCfgGrace((e.currentTarget as HTMLInputElement).value)}
                  />
                  <span class="suffix">天</span>
                </span>
              </label>
              <label
                class="lf"
                title="命中的包只做文件级比对，不进 SQL 清单；逗号分隔，* 匹配任意字符，不分大小写"
              >
                SQL 清单排除包
                <span class="field">
                  <input
                    type="text"
                    id="inp-cfg-sqlexcl"
                    class="sans"
                    value={cfgSqlExcl}
                    placeholder="database-*.zip"
                    onInput={(e) => setCfgSqlExcl((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>
            </div>
            <div class="df-cfg-foot">
              <button
                type="submit"
                class="btn btn-tinted"
                id="btn-save-diff-cfg"
                disabled={!cfgLoaded || cfgBusy}
              >
                {cfgBusy ? "保存中…" : cfgLoaded ? "保存规则" : "加载中…"}
              </button>
              {cfgMsg && (
                <span
                  class={"msg " + (cfgMsg.err ? "err" : "ok")}
                  id="diff-cfg-msg"
                  aria-live="polite"
                >
                  {cfgMsg.text}
                </span>
              )}
            </div>
          </form>
        </details>
      )}
    </div>
  );
}

const root = document.getElementById("diff-app");
const mount = document.getElementById("diff-mount");
if (root && mount) {
  let targetParam = "";
  try {
    targetParam = new URLSearchParams(window.location.search).get("target") || "";
  } catch {
    targetParam = "";
  }
  mount.textContent = "";
  render(
    <DiffApp
      initialReportId={root.getAttribute("data-report-id") || ""}
      canSql={root.getAttribute("data-can-sql") === "1"}
      canManage={root.getAttribute("data-can-manage") === "1"}
      isAdmin={root.getAttribute("data-admin") === "1"}
      csrf={root.getAttribute("data-csrf") || ""}
      targetParam={targetParam}
    />,
    mount,
  );
}
