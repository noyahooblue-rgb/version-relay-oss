// Redesign v2 visual pass: 审计日志 (/admin/audit).
//
// Follows docs/design-system.md:
// - Single primary workspace card (.aud-main): header with live count +
//   quick time-range .seg + search inputs, custom datetime pickers shown
//   only when 「自定义」 is active, and a crisp read-only table below.
// - Empty cells stay blank (no "—"); every log field renders as JSX text
//   (never raw HTML); legacy unparsed rows show a 「旧格式」 badge.
// - Five states covered: skeleton loading, empty query result, truncated
//   pagination, error + retry, and 401 isAuthError / 403 forbidden recovery.

import { render } from "preact";
import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { ApiError, errorCode, errorMessage, isAuthError, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";

type QuickRange = "1" | "7" | "30" | "90" | "custom";

type AuditQuery = {
  from?: string;
  to?: string;
  user?: string;
  action?: string;
  object?: string;
};

type AuditEntry = {
  time?: string;
  name?: string;
  login?: string;
  ip?: string;
  action?: string;
  object?: string;
  result?: string;
  legacy?: boolean;
  raw?: string;
};

type AuditListResp = {
  entries?: AuditEntry[];
  total?: number;
  page?: number;
  page_size?: number;
  truncated?: boolean;
};

type VRCBridge = { fmtTime?: (t?: string) => string };
const fmtTime = (t?: string): string => {
  const fn = (window as unknown as { VRC?: VRCBridge }).VRC?.fmtTime;
  return fn ? fn(t) : (t || "");
};

const DAY_MS = 86400000;
const QUICK_OPTS: ReadonlyArray<readonly [QuickRange, string]> = [
  ["1", "最近 24 小时"],
  ["7", "最近 7 天"],
  ["30", "最近 30 天"],
  ["90", "最近 90 天"],
  ["custom", "自定义"],
];

function rfc3339(d: Date): string {
  return d.toISOString().replace(/\.\d{3}Z$/, "Z");
}

function parseLocalTime(v: string): string {
  if (!v) return "";
  const d = new Date(v);
  return Number.isNaN(d.getTime()) ? "" : rfc3339(d);
}

function rangeLabel(q: AuditQuery, quick: QuickRange): string {
  if (!q.from && !q.to) return "最近 7 天";
  if (quick !== "custom") {
    const found = QUICK_OPTS.find(([k]) => k === quick);
    if (found) return found[1];
  }
  const a = q.from ? fmtTime(q.from) : "结束前 7 天";
  const b = q.to ? fmtTime(q.to) : "现在";
  return a + " — " + b;
}

function resultTone(res?: string): string {
  const s = (res || "").trim();
  if (!s) return "";
  if (s.includes("失败") || s.includes("拒绝") || s.includes("错误") || s.includes("不正确") || s.includes("异常")) return "danger";
  if (s.includes("未就绪") || s.includes("中断") || s.includes("警告")) return "pending";
  if (s.startsWith("成功") || s.startsWith("已保存") || s.startsWith("已清除")) return "sealed";
  return "";
}

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname || "/admin/audit");
}

function AuditApp({ csrf }: { csrf: string }) {
  const [quick, setQuick] = useState<QuickRange>("7");
  const [fromVal, setFromVal] = useState("");
  const [toVal, setToVal] = useState("");
  const [userVal, setUserVal] = useState("");
  const [actionVal, setActionVal] = useState("");
  const [objectVal, setObjectVal] = useState("");

  const [applied, setApplied] = useState<AuditQuery>({});
  const [appliedQuick, setAppliedQuick] = useState<QuickRange>("7");
  const [data, setData] = useState<AuditListResp | null>(null);
  const [loading, setLoading] = useState(true);
  const [formErr, setFormErr] = useState("");
  const [reqErr, setReqErr] = useState<{ kind: "auth" | "forbidden" | "err"; title: string; detail: string } | null>(null);

  const seqRef = useRef(0);
  const lastAttemptRef = useRef<{ q: AuditQuery; page: number; quick: QuickRange }>({ q: {}, page: 1, quick: "7" });

  const runQuery = useCallback(async (q: AuditQuery, page: number, qKind: QuickRange) => {
    const mine = ++seqRef.current;
    lastAttemptRef.current = { q, page, quick: qKind };
    setLoading(true);
    setFormErr("");
    setReqErr(null);
    try {
      const resp = await postJSON<AuditListResp>("/api/admin/audit/list", csrf, { ...q, page });
      if (mine !== seqRef.current) return;
      setApplied(q);
      setAppliedQuick(qKind);
      setData(resp);
    } catch (e) {
      if (mine !== seqRef.current) return;
      const c = errorCode(e);
      const detail = e instanceof ApiError && e.body && typeof (e.body as { detail?: unknown }).detail === "string"
        ? "（" + (e.body as { detail: string }).detail + "）"
        : "";
      if (isAuthError(e) || c === "unauthorized") {
        setReqErr({ kind: "auth", title: "登录已过期", detail: "当前会话已失效，重新登录后将返回审计日志。" });
      } else if ((e instanceof ApiError && e.status === 403) || c === "forbidden" || c === "admin_required") {
        setReqErr({ kind: "forbidden", title: "没有权限查看审计日志", detail: errorMessage(e) });
      } else {
        setReqErr({ kind: "err", title: "查询失败", detail: errorMessage(e) + detail });
      }
    } finally {
      if (mine === seqRef.current) setLoading(false);
    }
  }, [csrf]);

  useEffect(() => { void runQuery({}, 1, "7"); }, [runQuery]);

  const buildQuery = (qRange: QuickRange): { q?: AuditQuery; bad?: string } => {
    const q: AuditQuery = {};
    if (qRange === "custom") {
      const f = parseLocalTime(fromVal);
      const t = parseLocalTime(toVal);
      if (fromVal && !f) return { bad: "开始时间不是有效的日期时间" };
      if (toVal && !t) return { bad: "结束时间不是有效的日期时间" };
      if (f) q.from = f;
      if (t) q.to = t;
    } else if (qRange !== "7") {
      const now = new Date();
      q.from = rfc3339(new Date(now.getTime() - Number(qRange) * DAY_MS));
      q.to = rfc3339(now);
    }
    if (userVal.trim()) q.user = userVal.trim();
    if (actionVal.trim()) q.action = actionVal.trim();
    if (objectVal.trim()) q.object = objectVal.trim();
    return { q };
  };

  const onSubmit = (e: Event) => {
    e.preventDefault();
    const { q, bad } = buildQuery(quick);
    if (bad || !q) {
      setFormErr(bad || "查询条件不合法");
      return;
    }
    void runQuery(q, 1, quick);
  };

  const onReset = () => {
    setQuick("7");
    setFromVal("");
    setToVal("");
    setUserVal("");
    setActionVal("");
    setObjectVal("");
    setFormErr("");
    void runQuery({}, 1, "7");
  };

  const entries = data?.entries ?? [];
  const total = Number(data?.total) || 0;
  const pageSize = Number(data?.page_size) || 100;
  const page = Number(data?.page) || 1;
  const pages = Math.max(1, Math.ceil(total / pageSize));
  const showPager = Boolean(data && (total > pageSize || page > 1));
  const locked = reqErr?.kind === "forbidden";

  return (
    <section class="card aud-main">
      <header class="aud-head">
        <div class="aud-head-info">
          <span class="aud-title">操作记录</span>
          <span class="aud-count" id="aud-count">{!data && loading ? "…" : total ? total : "空"}</span>
          <span class="aud-range-tag" id="aud-sum" aria-live="polite">
            {rangeLabel(applied, appliedQuick)}
            {data ? " · 共 " + total + " 条" : ""}
            {data && total > 0 ? "（第 " + page + " / " + pages + " 页）" : ""}
          </span>
        </div>
        <div class="seg aud-seg" role="radiogroup" aria-label="时间范围">
          {QUICK_OPTS.map(([val, lbl]) => (
            <label key={val}>
              <input
                type="radio"
                name="aud-quick"
                value={val}
                checked={quick === val}
                disabled={locked}
                onChange={() => {
                  setQuick(val);
                  setFormErr("");
                  if (val !== "custom") {
                    setFromVal("");
                    setToVal("");
                  }
                }}
              />
              {lbl}
            </label>
          ))}
        </div>
      </header>

      <form class="aud-toolbar" id="aud-form" role="search" aria-label="筛选审计日志" noValidate onSubmit={onSubmit}>
        {quick === "custom" && (
          <div class="aud-custom-row">
            <label class="aud-field-wrap">
              <span class="aud-field-lbl">开始时间</span>
              <span class="field aud-dt-field">
                <input
                  type="datetime-local"
                  id="aud-from"
                  class="sans"
                  step="1"
                  disabled={locked}
                  value={fromVal}
                  onInput={(e) => setFromVal(e.currentTarget.value)}
                />
              </span>
            </label>
            <label class="aud-field-wrap">
              <span class="aud-field-lbl">结束时间（留空为现在）</span>
              <span class="field aud-dt-field">
                <input
                  type="datetime-local"
                  id="aud-to"
                  class="sans"
                  step="1"
                  disabled={locked}
                  value={toVal}
                  onInput={(e) => setToVal(e.currentTarget.value)}
                />
              </span>
            </label>
          </div>
        )}

        <div class="aud-inputs">
          <label class="field aud-input">
            <Icon name="search" class="i-sm" />
            <input
              type="text"
              id="aud-user"
              class="sans"
              autocomplete="off"
              spellcheck={false}
              disabled={locked}
              aria-label="操作人"
              placeholder="操作人（登录名或姓名）"
              value={userVal}
              onInput={(e) => setUserVal(e.currentTarget.value)}
            />
          </label>
          <label class="field aud-input">
            <input
              type="text"
              id="aud-action"
              class="sans"
              autocomplete="off"
              spellcheck={false}
              disabled={locked}
              aria-label="动作"
              placeholder="动作（如 删除、登录）"
              value={actionVal}
              onInput={(e) => setActionVal(e.currentTarget.value)}
            />
          </label>
          <label class="field aud-input">
            <input
              type="text"
              id="aud-object"
              class="sans"
              autocomplete="off"
              spellcheck={false}
              disabled={locked}
              aria-label="对象路径"
              placeholder="对象路径关键词"
              value={objectVal}
              onInput={(e) => setObjectVal(e.currentTarget.value)}
            />
          </label>
          <div class="aud-btns">
            <button type="button" class="btn btn-sm btn-ghost" id="aud-reset" disabled={locked || loading} onClick={onReset}>重置</button>
            <button type="submit" class={reqErr?.kind === "auth" ? "btn btn-sm" : "btn btn-sm btn-primary"} id="aud-go" disabled={locked || loading}>
              <Icon name="search" class="i-sm" />{loading ? "查询中…" : "查询"}
            </button>
          </div>
        </div>
        <p class="aud-form-err" id="aud-msg" role="alert" hidden={!formErr}>{formErr}</p>
      </form>

      <div class="aud-body" id="aud-table" aria-busy={loading ? "true" : undefined}>
        {reqErr ? (
          <div class="aud-blank">
            <span class="aud-blank-art" data-tone="danger"><Icon name="alert" /></span>
            <h3>{reqErr.title}</h3>
            <p>{reqErr.detail}</p>
            <div class="aud-blank-acts">
              {reqErr.kind === "auth" ? (
                <a class="btn btn-sm btn-primary" href={loginHref()}>重新登录</a>
              ) : reqErr.kind === "err" ? (
                <button
                  type="button"
                  class="btn btn-sm"
                  onClick={() => void runQuery(lastAttemptRef.current.q, lastAttemptRef.current.page, lastAttemptRef.current.quick)}
                >
                  重试
                </button>
              ) : (
                <a class="btn btn-sm" href="/browse/">返回版本库</a>
              )}
            </div>
          </div>
        ) : !data && loading ? (
          <div class="aud-skeleton" aria-hidden="true"><i /><i /><i /><i /><i /></div>
        ) : !entries.length ? (
          <div class="aud-blank">
            <span class="aud-blank-art" data-tone="idle"><Icon name="file" /></span>
            <h3>{total ? "这一页没有记录" : "没有匹配的记录"}</h3>
            <p>{total ? "返回第 1 页查看最新记录。" : "调整时间范围或筛选关键词后再查询。"}</p>
            <div class="aud-blank-acts">
              {total ? (
                <button type="button" class="btn btn-sm" onClick={() => void runQuery(applied, 1, appliedQuick)}>回到第 1 页</button>
              ) : (
                <button type="button" class="btn btn-sm" onClick={onReset}>恢复默认条件</button>
              )}
            </div>
          </div>
        ) : (
          <table class="aud-table" aria-label="审计日志">
            <thead>
              <tr>
                <th class="aud-col-time">时间</th>
                <th class="aud-col-who">操作人</th>
                <th class="aud-col-ip">来源 IP</th>
                <th class="aud-col-act">动作</th>
                <th class="aud-col-obj">对象</th>
                <th class="aud-col-res">结果</th>
              </tr>
            </thead>
            <tbody id="aud-rows">
              {entries.map((e, i) => {
                const timeStr = fmtTime(e.time);
                if (e.legacy) {
                  return (
                    <tr class="aud-trow aud-row is-legacy" data-legacy="1" key={i}>
                      <td class="aud-col-time aud-time mono-num">{timeStr}</td>
                      <td colSpan={5}>
                        <div class="aud-raw">
                          <span class="cap aud-old" data-tone="legacy" title="0.8.2 之前写下的原文行">旧格式</span>
                          <span class="mono aud-raw-text">{e.raw || ""}</span>
                        </div>
                      </td>
                    </tr>
                  );
                }
                const blank = (s?: string) => {
                  const v = (s || "").trim();
                  return !v || v === "-" ? "" : v;
                };
                const whoName = blank(e.name) || blank(e.login);
                const ipVal = blank(e.ip);
                const objVal = blank(e.object);
                const whoTip = [blank(e.login), ipVal].filter(Boolean).join(" · ");
                const rTone = resultTone(e.result);
                return (
                  <tr class="aud-trow aud-row" key={i}>
                    <td class="aud-col-time aud-time mono-num" data-l="时间">{timeStr}</td>
                    <td class="aud-col-who" data-l="操作人">
                      {whoName ? (
                        <span class="who" title={whoTip || undefined}>{whoName}</span>
                      ) : ""}
                    </td>
                    <td class="aud-col-ip mono" data-l="来源 IP">{ipVal}</td>
                    <td class="aud-col-act aud-action" data-l="动作">{blank(e.action)}</td>
                    <td class="aud-col-obj mono" data-l="对象" title={objVal || undefined}>{objVal}</td>
                    <td class="aud-col-res" data-l="结果" data-tone={rTone}>{blank(e.result)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>

      <nav class="aud-pager" id="aud-pager" aria-label="分页" hidden={!showPager}>
        <button
          type="button"
          class="btn btn-sm"
          id="aud-prev"
          disabled={page <= 1 || loading}
          onClick={() => void runQuery(applied, page - 1, appliedQuick)}
        >
          上一页
        </button>
        <span class="aud-page-num" id="aud-page">第 {page} / {pages} 页</span>
        <button
          type="button"
          class="btn btn-sm"
          id="aud-next"
          disabled={!data?.truncated || loading}
          onClick={() => void runQuery(applied, page + 1, appliedQuick)}
        >
          下一页
        </button>
      </nav>
    </section>
  );
}

const mount = document.getElementById("audit-app");
if (mount) {
  mount.textContent = "";
  render(<AuditApp csrf={mount.dataset["csrf"] ?? ""} />, mount);
}
