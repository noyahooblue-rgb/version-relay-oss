// Redesign v2 visual pass: 开放范围与功能开关 (/settings/access).
//
// Follows docs/design-system.md:
// - One working surface (.ac-main): header with live summary, unsaved
//   indicator, Reset, and the page's single primary Save action.
// - Feature switches use Apple-style role="switch" toggles paired with
//   shared .seg segmented scope selectors (dimmed when switched off).
// - Developer subnet allowlist uses .field with .suffix ("最宽 /16"),
//   live coverage preview, blur/submit error styling (.field.is-invalid),
//   a clean tabular list with quiet .btn-del icon actions, and a guided
//   empty state.
// - Five states covered: skeleton loading, load error + retry, 401
//   isAuthError recovery with login link, empty allowlist, and normal.
// - Action outcomes use toasts instead of a persistent inline status line;
//   security details live in a collapsible section below.

import { render } from "preact";
import { useCallback, useEffect, useState } from "preact/hooks";
import { errorMessage, isAuthError, postJSON } from "../lib/api";
import { parseIPv4CIDR } from "../lib/cidr";
import { Icon, type IconName } from "../lib/icons";
import { toast } from "../lib/vr";

type Scope = "anonymous" | "login";
type Policy = {
  features: Record<string, boolean>;
  scopes: Record<string, string>;
  dev_cidrs: string[] | null;
};

type FeatureMeta = {
  key: string;
  name: string;
  desc: string;
  icon: IconName;
  tone: string;
};

const FEATURES: ReadonlyArray<FeatureMeta> = [
  { key: "pkg_browse", name: "包内浏览", desc: "网页逐层展开 zip / jar 目录，关闭后退回仅下载", icon: "folder", tone: "primary" },
  { key: "pkg_download", name: "单文件下载", desc: "按包内路径单独下载单个文件并提供永久链接", icon: "download", tone: "sealed" },
  { key: "pkg_preview", name: "文本与媒体预览", desc: "预览文本（GBK / UTF-8 自动识别，限前 2 MB）、PDF 与图片", icon: "eye", tone: "uploaded" },
  { key: "pkg_search", name: "包内搜索", desc: "跨层级检索包内文件名与类名", icon: "search", tone: "feature" },
  { key: "diff", name: "版本比对（预留）", desc: "文件级与目录级差异报告", icon: "diff", tone: "pending" },
  { key: "sql_list", name: "SQL 变更清单（预留）", desc: "SQL / Mapper / Class 常量池变更汇总", icon: "database", tone: "uploaded" },
];

const clone = (p: Policy): Policy => JSON.parse(JSON.stringify(p)) as Policy;

function policiesEqual(a: Policy | null, b: Policy | null): boolean {
  if (!a || !b) return true;
  for (const f of FEATURES) {
    if (Boolean(a.features?.[f.key]) !== Boolean(b.features?.[f.key])) return false;
    if ((a.scopes?.[f.key] || "login") !== (b.scopes?.[f.key] || "login")) return false;
  }
  const ca = a.dev_cidrs ?? [];
  const cb = b.dev_cidrs ?? [];
  if (ca.length !== cb.length) return false;
  return ca.every((v, i) => v === cb[i]);
}

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname || "/settings/access");
}

function FeatureList({ policy, onChange }: { policy: Policy; onChange: (p: Policy) => void }) {
  return (
    <div id="access-features-list">
      {FEATURES.map((meta) => {
        const enabled = !!policy.features?.[meta.key];
        const scope = (policy.scopes?.[meta.key] as Scope | undefined) || "login";
        const groupName = "scope-" + meta.key;
        return (
          <div class="ac-feat-row" data-enabled={enabled ? "1" : "0"} key={meta.key}>
            <span class="ac-ficon" data-tone={meta.tone}><Icon name={meta.icon} /></span>
            <div class="ac-ftext">
              <div class="ac-fname">{meta.name}</div>
              <div class="ac-fdesc">{meta.desc}</div>
            </div>
            <div class="ac-fcontrols">
              <label class="ac-switch">
                <input
                  type="checkbox"
                  role="switch"
                  aria-label={"启用" + meta.name}
                  data-feat-toggle={meta.key}
                  checked={enabled}
                  onChange={(e) => {
                    const p = clone(policy);
                    p.features = { ...p.features, [meta.key]: e.currentTarget.checked };
                    onChange(p);
                  }}
                />
                <span class="ac-switch-track" aria-hidden="true" />
                <span class="ac-switch-lbl">{enabled ? "已开" : "关闭"}</span>
              </label>
              <div
                class="seg ac-seg"
                role="radiogroup"
                aria-label={meta.name + "访问范围"}
                data-feat-scope={meta.key}
                data-disabled={enabled ? "0" : "1"}
                title={enabled ? undefined : "开启该功能后可调整访问范围"}
              >
                <label>
                  <input
                    type="radio"
                    name={groupName}
                    value="anonymous"
                    checked={scope === "anonymous"}
                    disabled={!enabled}
                    onChange={() => {
                      const p = clone(policy);
                      p.scopes = { ...p.scopes, [meta.key]: "anonymous" };
                      onChange(p);
                    }}
                  />
                  免登录
                </label>
                <label>
                  <input
                    type="radio"
                    name={groupName}
                    value="login"
                    checked={scope === "login"}
                    disabled={!enabled}
                    onChange={() => {
                      const p = clone(policy);
                      p.scopes = { ...p.scopes, [meta.key]: "login" };
                      onChange(p);
                    }}
                  />
                  需登录（含开发网段）
                </label>
              </div>
            </div>
          </div>
        );
      })}
    </div>
  );
}

function SubnetSection({ policy, onChange }: { policy: Policy; onChange: (p: Policy) => void }) {
  const [input, setInput] = useState("");
  const [touched, setTouched] = useState(false);
  const trimmed = input.trim();
  const info = parseIPv4CIDR(input);
  const list = policy.dev_cidrs ?? [];

  // Show errors immediately for explicitly over-wide prefixes (e.g. /8),
  // otherwise validate on blur / submit to avoid flashing errors mid-typing.
  const overWide = !info.valid && info.canonical !== undefined;
  const showError = Boolean(trimmed) && !info.valid && (touched || overWide);

  let preview = "输入地址或网段后显示覆盖范围，宽于 /16 将被拒绝。";
  let tone = "";
  if (trimmed) {
    if (info.valid) {
      preview = "覆盖范围：" + info.canonical + "（" + info.startIP + " – " + info.endIP + "，共 " + info.count.toLocaleString() + " 个地址）";
      tone = "ok";
    } else if (showError) {
      preview = "不可添加：" + (info.error ?? "");
      tone = "err";
    }
  }

  const add = () => {
    setTouched(true);
    if (!info.valid) return;
    const p = clone(policy);
    const cur = p.dev_cidrs ?? [];
    if (cur.includes(info.canonical)) {
      toast("网段 " + info.canonical + " 已在名单中");
      setInput("");
      setTouched(false);
      return;
    }
    cur.push(info.canonical);
    p.dev_cidrs = cur;
    setInput("");
    setTouched(false);
    onChange(p);
    toast("已添加网段 " + info.canonical);
  };

  const remove = (idx: number, cidr: string) => {
    const p = clone(policy);
    p.dev_cidrs = list.filter((_, i) => i !== idx);
    onChange(p);
    toast("已移除网段 " + cidr);
  };

  return (
    <>
      <div class="ac-sec-head ac-sec-head-top">
        <div class="ac-sec-title-wrap">
          <span class="ac-sec-title">开发网段名单</span>
          <span class="ac-count">{list.length ? list.length : "空"}</span>
        </div>
        <span class="ac-sec-desc">仅对上方只读功能免登，不含任何写操作</span>
      </div>
      <div class="ac-cidr-panel">
        <div class="ac-cidr-form">
          <label class={"field ac-cidr-field" + (showError ? " is-invalid" : "")}>
            <Icon name="network" class="i-sm" />
            <input
              type="text"
              id="cidr-input"
              autocomplete="off"
              aria-label="开发网段或 IPv4 地址"
              aria-invalid={showError ? "true" : undefined}
              aria-describedby="cidr-live-preview"
              placeholder="输入 IPv4 地址或网段，如 203.0.113.0/24"
              value={input}
              onInput={(e) => {
                setInput(e.currentTarget.value);
                if (!e.currentTarget.value.trim()) setTouched(false);
              }}
              onBlur={() => { if (trimmed) setTouched(true); }}
              onKeyDown={(e) => {
                if (e.key === "Enter") add();
                if (e.key === "Escape") { setInput(""); setTouched(false); }
              }}
            />
            <span class="suffix">最宽 /16</span>
          </label>
          <button
            type="button"
            id="btn-add-cidr"
            class="btn btn-sm btn-tinted"
            disabled={!info.valid}
            title={info.valid ? undefined : "请输入合法的 IPv4 地址或 /16 至 /32 网段"}
            onClick={add}
          >
            <Icon name="plus" class="i-sm" />添加网段
          </button>
        </div>
        <div id="cidr-live-preview" class="ac-cidr-preview" data-tone={tone} aria-live="polite">{preview}</div>
      </div>
      <div id="cidr-list">
        {!list.length ? (
          <div class="ac-blank ac-blank-compact">
            <span class="ac-blank-art" data-tone="idle"><Icon name="network" /></span>
            <h3>尚未配置开发网段</h3>
            <p>添加开发机 IP 或网段后，来自该网段的只读请求按已登录对待。</p>
          </div>
        ) : (
          <table class="ac-table">
            <thead>
              <tr>
                <th>网段</th>
                <th class="ac-col-range">覆盖范围</th>
                <th class="num ac-col-count">地址数</th>
                <th class="ac-col-act"><span class="sr-only">操作</span></th>
              </tr>
            </thead>
            <tbody>
              {list.map((c, idx) => {
                const ci = parseIPv4CIDR(c);
                const range = ci.valid ? ci.startIP + " – " + ci.endIP : "";
                const countTxt = ci.valid ? ci.count.toLocaleString() + " 个" : "";
                return (
                  <tr class="ac-row" key={c}>
                    <td>
                      <div class="ac-cidr-cell">
                        <span class="ac-ficon" data-tone="feature"><Icon name="network" /></span>
                        <div class="ac-ftext">
                          <span class="ac-cidr-code">{c}</span>
                          {ci.valid && <span class="ac-cidr-sub">{range}（{countTxt}地址）</span>}
                        </div>
                      </div>
                    </td>
                    <td class="ac-col-range ac-cidr-range">{range}</td>
                    <td class="num ac-col-count">{countTxt}</td>
                    <td class="ac-col-act">
                      <button
                        type="button"
                        class="btn btn-sm btn-del btn-icon ac-del"
                        data-del-cidr={idx}
                        title="移除网段"
                        aria-label={"移除 " + c}
                        onClick={() => remove(idx, c)}
                      >
                        <Icon name="trash" class="i-sm" />
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </>
  );
}

function SecurityNote() {
  const [open, setOpen] = useState(false);
  return (
    <section class="card section ac-sec" data-open={open ? "1" : "0"}>
      <button type="button" class="ac-sec-toggle" aria-expanded={open} onClick={() => setOpen(!open)}>
        <Icon name="chevron" class="i-sm ac-chev" />
        <span class="ac-sec-toggle-title">安全说明</span>
        <span class="ac-sec-toggle-hint">开发网段仅放行只读功能，所有写操作强制登录与 CSRF 校验</span>
      </button>
      {open && (
        <div class="ac-sec-body">
          <p>开发网段只对包内浏览、单文件下载、文本预览、包内搜索、版本比对、SQL 变更清单等<b>只读功能</b>按已登录对待。</p>
          <p>任何上传、封版、删除、配置修改等写接口均强制要求登录与 CSRF 校验，所有访问与拦截均按来源 IP 记入审计日志。</p>
        </div>
      )}
    </section>
  );
}

function AccessApp({ csrf }: { csrf: string }) {
  const [policy, setPolicy] = useState<Policy | null>(null);
  const [saved, setSaved] = useState<Policy | null>(null);
  const [loadErr, setLoadErr] = useState("");
  const [authExpired, setAuthExpired] = useState(false);
  const [saving, setSaving] = useState(false);

  const load = useCallback(async () => {
    setLoadErr("");
    setAuthExpired(false);
    try {
      const r = await postJSON<{ policy: Policy }>("/api/admin/access/get", csrf);
      setPolicy(clone(r.policy));
      setSaved(clone(r.policy));
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      setLoadErr(errorMessage(e) || "加载配置失败");
    }
  }, [csrf]);

  useEffect(() => { void load(); }, [load]);

  const dirty = !policiesEqual(policy, saved);
  const enabledCount = policy ? FEATURES.filter((f) => Boolean(policy.features?.[f.key])).length : 0;

  const save = async () => {
    if (!policy || saving) return;
    setSaving(true);
    setAuthExpired(false);
    try {
      const r = await postJSON<{ policy: Policy }>("/api/admin/access/set", csrf, policy);
      setPolicy(clone(r.policy));
      setSaved(clone(r.policy));
      toast("已保存开放范围与功能开关");
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        toast("登录已过期，请重新登录后保存", { error: true });
      } else {
        toast(errorMessage(e) || "保存失败", { error: true });
      }
    } finally {
      setSaving(false);
    }
  };

  const reset = () => {
    if (!saved) return;
    setPolicy(clone(saved));
    toast("已恢复上次保存的配置");
  };

  return (
    <>
      <section class="card ac-main" id="access-features-card">
        <header class="ac-head">
          <div class="ac-head-info">
            <span class="ac-summary">
              {!policy ? (loadErr ? "配置加载失败" : "正在加载配置…") : "已启用 " + enabledCount + " / " + FEATURES.length + " 项功能"}
            </span>
            {dirty && <span class="ac-dirty" aria-live="polite">未保存更改</span>}
          </div>
          <div class="ac-head-acts">
            <button
              type="button"
              id="btn-access-reset"
              class="btn btn-sm"
              disabled={!saved || !dirty || saving}
              title={!dirty ? "当前没有未保存的更改" : undefined}
              onClick={reset}
            >
              重置
            </button>
            <button
              type="button"
              id="btn-access-save"
              class={authExpired ? "btn btn-sm" : "btn btn-sm btn-primary"}
              disabled={!policy || !dirty || saving}
              title={!dirty ? "修改配置后可保存" : undefined}
              onClick={() => void save()}
            >
              {saving ? "保存中…" : "保存配置"}
            </button>
          </div>
        </header>

        {authExpired && policy && (
          <div class="ac-auth-bar" role="alert">
            <span class="ac-auth-bar-msg">
              <Icon name="alert" class="i-sm" />登录已过期，当前修改已保留，重新登录后可继续保存
            </span>
            <a class="btn btn-sm btn-primary" href={loginHref()}>重新登录</a>
          </div>
        )}

        {loadErr ? (
          <div class="ac-blank" id="access-loading">
            <span class="ac-blank-art" data-tone="danger"><Icon name="alert" /></span>
            <h3>{authExpired ? "登录已过期" : "配置加载失败"}</h3>
            <p>{authExpired ? "当前会话已失效，重新登录后将返回本页。" : loadErr}</p>
            <div class="ac-blank-acts">
              {authExpired ? (
                <a class="btn btn-sm btn-primary" href={loginHref()}>重新登录</a>
              ) : (
                <button type="button" class="btn btn-sm" onClick={() => void load()}>重试</button>
              )}
            </div>
          </div>
        ) : !policy ? (
          <div class="ac-skeleton" id="access-loading" aria-hidden="true"><i /><i /><i /><i /></div>
        ) : (
          <>
            <div class="ac-sec-head">
              <span class="ac-sec-title">功能开关与开放范围</span>
              <span class="ac-sec-desc">关闭后对应入口退回基础下载，开启后可分项设置两档访问范围</span>
            </div>
            <FeatureList policy={policy} onChange={setPolicy} />
            <SubnetSection policy={policy} onChange={setPolicy} />
          </>
        )}
      </section>

      <SecurityNote />
    </>
  );
}

const mount = document.getElementById("access-app");
if (mount) {
  mount.textContent = "";
  render(<AccessApp csrf={mount.dataset["csrf"] ?? ""} />, mount);
}
