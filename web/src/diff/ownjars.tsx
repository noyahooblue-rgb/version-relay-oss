// 0.9.4: 比对名单. Which of the jars under lib are our own: those are
// opened and compared, the others only by name and version.

import { useRef, useState } from "preact/hooks";
import { errorMessage, isAuthError, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";
import { toast } from "../lib/vr";
import type { DiffConfigResp, OwnCandidate, OwnCandidatesResp } from "./types";

/** One name per line; commas and spaces separate too. */
export function namesIn(text: string): string[] {
  const seen = new Set<string>();
  return text.split(/[\s,，;；、]+/).filter((n) => {
    const k = n.toLowerCase();
    if (!n || seen.has(k)) return false;
    seen.add(k);
    return true;
  });
}

export function OwnJars({ csrf, onAuthExpired }: { csrf: string; onAuthExpired: () => void }) {
  const [jars, setJars] = useState<OwnCandidate[] | null>(null);
  const [saved, setSaved] = useState(true);
  const [text, setText] = useState("");
  const [find, setFind] = useState("");
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<{ err?: boolean; text: string } | null>(null);
  const loading = useRef(false);

  const fail = (e: unknown, fallback: string) => {
    if (isAuthError(e)) onAuthExpired();
    else setMsg({ err: true, text: errorMessage(e) || fallback });
  };
  const load = async () => {
    if (jars || loading.current) return;
    loading.current = true;
    setMsg(null);
    try {
      const cfg = await postJSON<DiffConfigResp>("/api/admin/diff/config/get", csrf, {});
      const d = await postJSON<OwnCandidatesResp>("/api/admin/diff/own-modules", csrf, {});
      const list = d.jars || [];
      setSaved(d.saved);
      setText((d.saved ? cfg.config?.own_modules || [] : list.filter((j) => j.suggest).map((j) => j.name)).join("\n"));
      setJars(list);
    } catch (e) {
      fail(e, "读取失败");
    } finally {
      loading.current = false;
    }
  };

  const names = namesIn(text);
  const picked = new Set(names.map((n) => n.toLowerCase()));
  const known = new Set((jars || []).map((j) => j.name.toLowerCase()));
  const unseen = names.filter((n) => !known.has(n.toLowerCase().replace(/\.jar$/, "")));
  const q = find.trim().toLowerCase();
  const shown = (jars || []).filter((j) => j.name.toLowerCase().includes(q));

  const toggle = (name: string, on: boolean) => {
    const rest = names.filter((n) => n.toLowerCase() !== name.toLowerCase());
    setText((on ? [...rest, name] : rest).join("\n"));
  };
  const save = async (ev: Event) => {
    ev.preventDefault();
    if (busy || !jars) return;
    setBusy(true);
    setMsg(null);
    try {
      const d = await postJSON<DiffConfigResp>("/api/admin/diff/config/set", csrf, { own_modules: names });
      setText((d.config?.own_modules || names).join("\n"));
      setSaved(true);
      setMsg({ text: "名单已保存。以前的结果不会变，会标出“名单改过，可以重新比”。" });
      toast("比对名单已保存");
    } catch (e) {
      fail(e, "保存失败");
    } finally {
      setBusy(false);
    }
  };

  return (
    <details class="card section df-fold" id="diff-own-box" onToggle={(e) => e.currentTarget.open && void load()}>
      <summary>
        <span class="df-fold-title">
          <Icon name="shield" />
          <span>比对名单：lib 里哪些 JAR 是自己的</span>
          <span class="muted t12">系统管理员配置</span>
        </span>
        <Icon name="chevron" class="df-fold-chev" />
      </summary>
      <form class="df-fold-body" onSubmit={save}>
        <p class="muted t13">
          名单里的 JAR 会打开，逐个文件比；名单外的当第三方，只列新引入、去掉、换版本，以及名字版本没变但内容变了的。部署模块自己的代码总是会比，不用写进来。
        </p>
        {jars && !saved && <p class="msg warn">还没有保存过名单，现在按以前的前缀判断。下面已按包名预先勾好，请核对后保存。</p>}
        {!jars && !msg && <p class="muted t13">正在从已有的正式版本里找 lib 下的 JAR…</p>}
        {jars && (
          <div class="df-own-grid">
            <div class="lf">
              <span>已有版本里的 JAR（{jars.length}）</span>
              <span class="field">
                <input type="search" value={find} placeholder="筛选" aria-label="筛选 JAR" onInput={(e) => setFind(e.currentTarget.value)} />
              </span>
              <div class="df-own-list" id="diff-own-list">
                {shown.map((j) => (
                  <label class="check-label" key={j.name} title={j.why || undefined}>
                    <span class="check">
                      <input
                        type="checkbox"
                        checked={picked.has(j.name.toLowerCase())}
                        onChange={(e) => toggle(j.name, e.currentTarget.checked)}
                      />
                      <svg class="ck" viewBox="0 0 22 22" aria-hidden="true">
                        <rect class="ck-bg" width="22" height="22" rx="7" />
                        <path class="ck-mark" d="M6 11.5l3.5 3.5L16 8" />
                      </svg>
                    </span>
                    <span class="mono df-wrap">{j.name}</span>
                    <span class="muted t12">{j.modules} 个模块在用</span>
                  </label>
                ))}
                {!shown.length && <p class="muted t13">没有找到</p>}
              </div>
            </div>
            <label class="lf">
              名单（{names.length}，一行一个，不写版本号，可以粘贴）
              <span class="field">
                <textarea id="inp-own-modules" class="mono" rows={14} value={text} onInput={(e) => setText(e.currentTarget.value)} />
              </span>
              {unseen.length > 0 && <span class="msg warn">已有版本里没见过：{unseen.join("、")}</span>}
            </label>
          </div>
        )}
        <div class="df-cfg-foot">
          <button type="submit" class="btn btn-tinted" id="btn-save-own" disabled={!jars || busy}>
            {busy ? "保存中…" : "保存名单"}
          </button>
          {msg && (
            <span class={"msg " + (msg.err ? "err" : "ok")} aria-live="polite">
              {msg.text}
            </span>
          )}
          {!jars && msg?.err && (
            <button type="button" class="btn btn-sm btn-ghost" onClick={() => void load()}>
              重试
            </button>
          )}
        </div>
      </form>
    </details>
  );
}
