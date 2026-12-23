// 版本命名规则 (/settings/naming, sysadmin).
//
// The rule decides how a version folder's name is read: product, version,
// sub-version, build. The administrator pastes real names, sees how each
// candidate rule reads them, and saves only then. Nothing here guesses:
// the server does all the reading (POST /api/admin/version-rule/preview),
// so the preview is exactly what the rest of the service will do.

import { render } from "preact";
import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { errorMessage, isAuthError, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";
import { confirmAsk, toast } from "../lib/vr";

type Row = {
  name: string;
  recognized: boolean;
  product?: string;
  version?: string;
  sub_version?: string;
  build?: string;
  newer_by?: string;
};
type Preset = { id: string; label: string; example: string; pattern: string; matched: number };
type Library = { total: number; recognized: number; lost_count: number; lost: string[] };
type Preview = {
  pattern: string;
  current: boolean;
  rows: Row[];
  presets: Preset[];
  suggest: string;
  library: Library;
};

const CUSTOM = "custom";
const PREVIEW_DELAY_MS = 350;

function resultOf(r: Row): { tone: string; text: string } {
  if (!r.recognized) return { tone: "pending", text: "认不出" };
  if (r.newer_by) return { tone: "idle", text: "旧版" };
  return { tone: "sealed", text: "最新" };
}

function NamingApp({ csrf }: { csrf: string }) {
  const [samples, setSamples] = useState("");
  const [current, setCurrent] = useState("");
  const [choice, setChoice] = useState("");
  const [custom, setCustom] = useState("");
  const [data, setData] = useState<Preview | null>(null);
  const [err, setErr] = useState("");
  const [authExpired, setAuthExpired] = useState(false);
  const [pending, setPending] = useState(true);
  const [saving, setSaving] = useState(false);
  const seq = useRef(0);

  const presets = data?.presets ?? [];
  const patternOf = (id: string) =>
    id === CUSTOM ? custom.trim() : (presets.find((p) => p.id === id)?.pattern ?? "");
  const pattern = choice ? patternOf(choice) : "";

  const preview = useCallback(
    async (rule: string, text: string) => {
      const mine = ++seq.current;
      try {
        const d = await postJSON<Preview>("/api/admin/version-rule/preview", csrf, {
          pattern: rule,
          names: text.split("\n"),
        });
        if (mine !== seq.current) return;
        setData(d);
        setErr("");
        setAuthExpired(false);
        setPending(false);
        if (!rule) {
          // First load: an empty rule asks for the one in force.
          setCurrent(d.pattern);
          const known = d.presets.find((p) => p.pattern === d.pattern);
          setChoice(known ? known.id : CUSTOM);
          setCustom(d.pattern);
        }
      } catch (e) {
        if (mine !== seq.current) return;
        if (isAuthError(e)) setAuthExpired(true);
        setErr(errorMessage(e) || "识别失败");
        setPending(false);
      }
    },
    [csrf],
  );

  useEffect(() => {
    void preview("", "");
  }, [preview]);

  useEffect(() => {
    if (!choice) return;
    seq.current++; // an answer still on its way is for the old input
    if (!pattern) {
      setErr("请填写规则");
      setPending(false);
      return;
    }
    setPending(true);
    const t = setTimeout(() => void preview(pattern, samples), PREVIEW_DELAY_MS);
    return () => clearTimeout(t);
  }, [choice, pattern, samples, preview]);

  if (!choice) {
    return (
      <section class="card nm-main">
        {err ? (
          <div class="empty">
            <h3>{authExpired ? "登录已过期" : "规则加载失败"}</h3>
            <p>{authExpired ? "重新登录后会回到本页。" : err}</p>
            {authExpired ? (
              <a class="btn btn-sm btn-primary" href="/login?next=/settings/naming">重新登录</a>
            ) : (
              <button type="button" class="btn btn-sm" onClick={() => void preview("", "")}>重试</button>
            )}
          </div>
        ) : (
          <p class="muted nm-loading">正在加载…</p>
        )}
      </section>
    );
  }

  const changed = pattern !== current;
  const rows = data?.rows ?? [];
  const lib = data?.library;
  const misread = rows.filter((r) => !r.recognized).length;
  const suggested = presets.find((p) => p.id === data?.suggest);
  const canSave = changed && !pending && !err && !saving;

  const save = async () => {
    if (!canSave || !lib) return;
    const cons = ["首页最新版、版本分组和“旧版”判断马上按新规则更新，比对结论在后台重算。", "版本文件和 JFrog 上的内容不受影响。"];
    if (misread) cons.unshift("贴的版本号里有 " + misread + " 个认不出。");
    if (lib.lost_count) {
      cons.unshift(
        "站内有 " + lib.lost_count + " 个版本现在能认出，换了以后认不出，不再参与最新版和比对，为它们手动选的比对基线也会作废：" +
          lib.lost.join("、") + (lib.lost_count > lib.lost.length ? " 等" : ""),
      );
    }
    const ok = await confirmAsk({ level: 2, title: "启用新的命名规则", cons, confirmText: "启用", danger: lib.lost_count > 0 });
    if (!ok) return;
    setSaving(true);
    try {
      await postJSON("/api/admin/diff/config/set", csrf, { version_pattern: pattern });
      setCurrent(pattern);
      toast("已启用新的命名规则");
      void preview(pattern, samples);
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast(errorMessage(e) || "保存失败", { error: true });
    } finally {
      setSaving(false);
    }
  };

  const count = (p: Preset) => (rows.length ? "认出 " + p.matched + " / " + rows.length : "");
  const badges = (p: string) => (p === current ? <span class="cap" data-tone="primary">正在用</span> : null);

  return (
    <section class="card nm-main">
      <div class="nm-block">
        <label class="lf">
          贴几个真实的版本号，每行一个
          <span class="field">
            <textarea
              id="nm-samples"
              rows={4}
              spellcheck={false}
              placeholder={"DEMO-G-APP_V01.1Y_B44.10\nDEMO-G-APP_V01.1Y_B44.11"}
              value={samples}
              onInput={(e) => setSamples(e.currentTarget.value)}
            />
          </span>
          <span class="note">最好有同一版本的前后两次构建，能看出新旧判断对不对。这里只预览，不会保存这些版本号。</span>
        </label>
      </div>

      <fieldset class="nm-block nm-rules">
        <legend>按哪种规则读</legend>
        {presets.map((p) => (
          <label class="nm-rule" key={p.id}>
            <input type="radio" name="nm-rule" value={p.id} checked={choice === p.id} onChange={() => setChoice(p.id)} />
            <span class="nm-rule-txt">
              <span class="nm-rule-name">
                {p.label}
                {badges(p.pattern)}
                {suggested?.id === p.id && p.pattern !== current && <span class="cap" data-tone="sealed">推荐</span>}
              </span>
              <span class="nm-rule-eg">例：{p.example}</span>
            </span>
            <span class="nm-rule-n">{count(p)}</span>
          </label>
        ))}
        <label class="nm-rule">
          <input
            type="radio"
            name="nm-rule"
            value={CUSTOM}
            checked={choice === CUSTOM}
            onChange={() => {
              setCustom(pattern || current);
              setChoice(CUSTOM);
            }}
          />
          <span class="nm-rule-txt">
            <span class="nm-rule-name">
              自己写
              {!presets.some((p) => p.pattern === current) && badges(current)}
            </span>
            <span class="nm-rule-eg">上面都不合适时，写正则表达式</span>
          </span>
        </label>
        {choice === CUSTOM && (
          <label class="lf nm-custom">
            正则表达式
            <span class={"field" + (err && !authExpired ? " is-invalid" : "")}>
              <input
                type="text"
                id="nm-pattern"
                spellcheck={false}
                autocomplete="off"
                value={custom}
                onInput={(e) => setCustom(e.currentTarget.value)}
              />
            </span>
            <span class="note">
              必须有 app（产品）、ver（版本）、build（构建号）三个分组，写作 (?P&lt;app&gt;…)；region（地区）和 sub（子版本）可以不写。不写 sub 时，版本末尾的字母就是子版本。
            </span>
          </label>
        )}
      </fieldset>

      <div class="nm-block" aria-live="polite" aria-busy={pending}>
        {err ? (
          <p class="msg err" role="alert">
            {authExpired ? "登录已过期，重新登录后再试。" : err}
            {authExpired && <a href="/login?next=/settings/naming">重新登录</a>}
          </p>
        ) : rows.length ? (
          <div class="nm-scroll">
            <table class="nm-table" id="nm-rows">
              <thead>
                <tr><th>版本号</th><th>产品</th><th>版本</th><th>子版本</th><th>构建号</th><th>判断</th></tr>
              </thead>
              <tbody>
                {rows.map((r) => {
                  const v = resultOf(r);
                  return (
                    <tr key={r.name}>
                      <td class="nm-name">{r.name}</td>
                      <td>{r.product}</td>
                      <td>{r.version}</td>
                      <td>{r.recognized ? r.sub_version || <span class="muted">没有</span> : ""}</td>
                      <td>{r.build}</td>
                      <td><span class="cap" data-tone={v.tone}>{v.text}</span></td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        ) : (
          <p class="muted">贴上版本号后，这里显示每个号被读成什么。</p>
        )}
        {rows.length > 0 && !err && (
          <p class="note nm-hint">
            {suggested || !misread
              ? "请核对产品、版本和构建号有没有读错位。产品和子版本都相同的才互相比较新旧。"
              : "没有一条现成的规则能认出全部版本号，可以选「自己写」。"}
          </p>
        )}
      </div>

      <footer class="nm-foot">
        <span class="nm-lib">
          {lib && !err && (lib.total
            ? "站内 " + lib.total + " 个版本，这条规则认出 " + lib.recognized + " 个" + (lib.lost_count ? "，比现在少认 " + lib.lost_count + " 个" : "")
            : "站内还没有版本")}
        </span>
        <button type="button" class="btn btn-primary" id="nm-save" disabled={!canSave} onClick={() => void save()}>
          <Icon name="check" class="i-sm" />
          {saving ? "保存中…" : changed ? "启用这条规则" : "正在用这条规则"}
        </button>
      </footer>
    </section>
  );
}

const mount = document.getElementById("naming-app");
if (mount) {
  const csrf = mount.getAttribute("data-csrf") || "";
  mount.textContent = "";
  render(<NamingApp csrf={csrf} />, mount);
}
