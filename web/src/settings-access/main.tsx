// Redesign v2 batch 7: 开放范围与功能开关 on the new front-end stack.
// Same endpoints, texts and behaviour as settings-access.js: edits stay
// local until 保存配置; 重置 returns to the last saved policy.

import { render } from "preact";
import { useEffect, useState } from "preact/hooks";
import { errorMessage, postJSON } from "../lib/api";
import { parseIPv4CIDR } from "../lib/cidr";
import { toast } from "../lib/vr";

type Scope = "anonymous" | "login";
type Policy = {
  features: Record<string, boolean>;
  scopes: Record<string, string>;
  dev_cidrs: string[] | null;
};

const LABELS: ReadonlyArray<readonly [string, string, string]> = [
  ["pkg_browse", "包内浏览", "网页逐层展开 zip / jar 目录，关闭后退回仅下载"],
  ["pkg_download", "单文件下载", "按包内路径单独下载单个文件并提供永久链接"],
  ["pkg_preview", "文本与媒体预览", "预览文本（GBK/UTF-8 自动识别，限前 2MB）、PDF 与图片"],
  ["pkg_search", "包内搜索", "跨层级检索包内文件名与类名"],
  ["diff", "版本比对（预留）", "第 3 批启用：文件级与目录级差异报告"],
  ["sql_list", "SQL 变更清单（预留）", "第 3 批启用：SQL / Mapper / Class 常量池变更汇总"],
];

const clone = (p: Policy): Policy => JSON.parse(JSON.stringify(p)) as Policy;

function Features({ policy, onChange }: { policy: Policy; onChange: (p: Policy) => void }) {
  return (
    <div id="access-features-list">
      {LABELS.map(([k, name, desc]) => {
        const enabled = !!policy.features?.[k];
        const scope = (policy.scopes?.[k] as Scope | undefined) || "login";
        return (
          <div class="grow-row access-row" key={k}>
            <div class="grow">
              <div class="semibold">{name}</div>
              <div class="muted t13">{desc}</div>
            </div>
            <label class="t13 access-toggle">
              <input type="checkbox" data-feat-toggle={k} checked={enabled}
                onChange={(e) => {
                  const p = clone(policy);
                  p.features = { ...p.features, [k]: e.currentTarget.checked };
                  onChange(p);
                }} />
              {" "}启用
            </label>
            <select class="input access-scope" data-feat-scope={k} value={scope} disabled={!enabled}
              onChange={(e) => {
                const p = clone(policy);
                p.scopes = { ...p.scopes, [k]: e.currentTarget.value };
                onChange(p);
              }}>
              <option value="anonymous">免登录</option>
              <option value="login">需登录（含开发网段）</option>
            </select>
          </div>
        );
      })}
    </div>
  );
}

function CIDRs({ policy, onChange }: { policy: Policy; onChange: (p: Policy) => void }) {
  const [input, setInput] = useState("");
  const info = parseIPv4CIDR(input);
  const list = policy.dev_cidrs ?? [];
  let preview = "输入网段后实时显示覆盖范围；宽于 /16 将被拒绝。";
  let tone = "";
  if (input.trim()) {
    if (info.valid) {
      preview = "覆盖范围：" + info.canonical + "（" + info.startIP + " – " + info.endIP + "，共 " + info.count.toLocaleString() + " 个地址）";
      tone = "ok";
    } else {
      preview = "不可添加：" + (info.error ?? "");
      tone = "err";
    }
  }
  const add = () => {
    if (!info.valid) return;
    const p = clone(policy);
    const cur = p.dev_cidrs ?? [];
    if (!cur.includes(info.canonical)) cur.push(info.canonical);
    p.dev_cidrs = cur;
    setInput("");
    onChange(p);
  };
  return (
    <div class="grow-row cidr-box">
      <div class="cidr-add">
        <input type="text" id="cidr-input" class="input grow" autocomplete="off" value={input}
          placeholder="输入 IPv4 地址或网段，如 203.0.113.0/24（最宽 /16）"
          onInput={(e) => setInput(e.currentTarget.value)}
          onKeyDown={(e) => { if (e.key === "Enter") add(); }} />
        <button type="button" id="btn-add-cidr" class="btn btn-tinted" disabled={!info.valid} onClick={add}>添加网段</button>
      </div>
      <div id="cidr-live-preview" class="t13 muted cidr-preview" data-tone={tone} aria-live="polite">{preview}</div>
      <div id="cidr-list" class="cidr-list">
        {!list.length ? <div class="muted t13">尚未配置开发网段。</div> : list.map((c, idx) => {
          const ci = parseIPv4CIDR(c);
          return (
            <div class="grow-row cidr-item" key={c}>
              <span class="mono semibold">{c}</span>
              <span class="grow muted t13">{ci.valid ? ci.startIP + " – " + ci.endIP + "（" + ci.count.toLocaleString() + " 个地址）" : ""}</span>
              <button type="button" class="btn btn-sm btn-ghost" data-del-cidr={idx}
                onClick={() => {
                  const p = clone(policy);
                  p.dev_cidrs = list.filter((_, i) => i !== idx);
                  onChange(p);
                }}>移除</button>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function AccessApp({ csrf }: { csrf: string }) {
  const [policy, setPolicy] = useState<Policy | null>(null);
  const [saved, setSaved] = useState<Policy | null>(null);
  const [loadErr, setLoadErr] = useState("");
  const [status, setStatus] = useState("修改后点击保存立即生效");
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    postJSON<{ policy: Policy }>("/api/admin/access/get", csrf).then(
      (r) => { setPolicy(clone(r.policy)); setSaved(clone(r.policy)); },
      (e) => setLoadErr(errorMessage(e) || "加载配置失败"),
    );
  }, [csrf]);

  const save = async () => {
    if (!policy) return;
    setSaving(true);
    setStatus("正在保存…");
    try {
      const r = await postJSON<{ policy: Policy }>("/api/admin/access/set", csrf, policy);
      setPolicy(clone(r.policy));
      setSaved(clone(r.policy));
      setStatus("配置已保存并生效");
      toast("开放范围与功能开关已保存");
    } catch (e) {
      const m = errorMessage(e) || "保存失败";
      setStatus(m);
      toast(m, { error: true });
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      <p class="group-title">功能开关与开放范围（两档）</p>
      <section class="card group section" id="access-features-card">
        {policy ? <Features policy={policy} onChange={setPolicy} />
          : <div class="grow-row muted t13" id="access-loading">{loadErr || "正在加载配置…"}</div>}
      </section>

      <p class="group-title">开发网段名单（仅对新只读功能免登，不含任何写操作）</p>
      <section class="card group section">
        {policy ? <CIDRs policy={policy} onChange={setPolicy} /> : <div class="grow-row muted t13">{loadErr || "正在加载配置…"}</div>}
      </section>

      <div class="banner section" data-tone="primary">
        <svg class="i" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9" /><path d="M12 11v5.5m0-9v.01" /></svg>
        <p class="grow">安全说明：开发网段只对「包内浏览、单文件下载、文本预览、包内搜索、比对、SQL 清单」等<b>只读功能</b>按已登录对待；任何上传、封版、删除、配置修改等写接口均强制要求登录与 CSRF 校验。所有访问与拦截均按来源 IP 记入审计日志。</p>
      </div>

      <div class="actionbar glass glass-strong set-bar" id="access-save-bar" role="region" aria-label="保存开放范围设置">
        <span class="grow t13" id="access-status-txt" aria-live="polite">{status}</span>
        <button type="button" id="btn-access-reset" class="btn" disabled={!saved}
          onClick={() => { if (saved) { setPolicy(clone(saved)); setStatus("已恢复上次保存的配置"); } }}>重置</button>
        <button type="button" id="btn-access-save" class="btn btn-primary" disabled={!policy || saving} onClick={save}>保存配置</button>
      </div>
    </>
  );
}

const mount = document.getElementById("access-app");
if (mount) {
  mount.textContent = "";
  render(<AccessApp csrf={mount.dataset["csrf"] ?? ""} />, mount);
}
