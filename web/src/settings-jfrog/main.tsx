// Redesign v2 visual pass: JFrog 仓库路径 (/settings/jfrog).
//
// Follows docs/design-system.md:
// - Single unified workspace card (.jf-main) with embedded current-effective
//   strip, template editor (.field .suffix + variable pills + permanent
//   collision warning + collapsible per-type overrides), live preview panel,
//   and dirty action bar (#set-bar) carrying the sole .btn-primary (demoted
//   when authExpired so only 重新登录 is primary).
// - No untouched red invalid border on initial empty load (§6b); preview
//   errors on non-empty templates surface visibly in #settings-result.
// - Full backend parity: server-side /api/jfrog/targets/preview, 409 conflict
//   refresh without overwriting draft, 401 isAuthError recovery, manager
//   read-only view naming system administrators' display names only.

import { render } from "preact";
import { useCallback, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { ApiError, errorCode, errorMessage, isAuthError, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";
import { toast } from "../lib/vr";

type TargetsSnapshot = {
  default: string;
  formal_override: string;
  func_override: string;
  revision?: number;
  updated_by?: string;
  updated_at?: string;
  updated_via?: string;
};

type PreviewKind = {
  template: string;
  sample_path: string;
};

type PreviewResp = {
  formal?: PreviewKind;
  func?: PreviewKind;
};

type InitialConfig = {
  csrf: string;
  revision: number;
  isAdmin: boolean;
  adminNames: string[];
  defaultTpl: string;
  formalOverride: string;
  funcOverride: string;
  updatedBy: string;
  updatedAt: string;
  updatedVia: string;
  effectSentence: string;
};

type VRCBridge = {
  fmtTime?: (t?: string) => string;
};

const fmtTime = (t?: string): string => {
  if (!t) return "";
  const fn = (window as unknown as { VRC?: VRCBridge }).VRC?.fmtTime;
  return fn ? fn(t) : t;
};

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname || "/settings/jfrog");
}

function HighlightedTemplate({ tpl }: { tpl: string }) {
  const parts = tpl.split(/(\{批次\}|\{类型\})/g);
  return (
    <span class="mono jf-tpl-hl">
      {parts.map((part, idx) =>
        part === "{批次}" || part === "{类型}" ? (
          <mark key={idx}>{part}</mark>
        ) : (
          <span key={idx}>{part}</span>
        ),
      )}
      <span class="jf-auto">〈版本文件夹名〉/</span>
    </span>
  );
}

function JFrogSettingsApp({ cfg }: { cfg: InitialConfig }) {
  const [saved, setSaved] = useState<TargetsSnapshot>({
    default: cfg.defaultTpl,
    formal_override: cfg.formalOverride,
    func_override: cfg.funcOverride,
    revision: cfg.revision,
    updated_by: cfg.updatedBy,
    updated_at: cfg.updatedAt,
    updated_via: cfg.updatedVia,
  });
  const [revision, setRevision] = useState<number>(cfg.revision);

  const [draftDefault, setDraftDefault] = useState(cfg.defaultTpl);
  const [draftFormal, setDraftFormal] = useState(cfg.formalOverride);
  const [draftFunc, setDraftFunc] = useState(cfg.funcOverride);
  const [sampleBatch, setSampleBatch] = useState("B20251125");
  const [advOpen, setAdvOpen] = useState(Boolean(cfg.formalOverride || cfg.funcOverride));

  const [touched, setTouched] = useState(false);
  const [previewData, setPreviewData] = useState<PreviewResp | null>(null);
  const [previewBusy, setPreviewBusy] = useState(false);
  const [invalidMsg, setInvalidMsg] = useState("");
  const [statusMsg, setStatusMsg] = useState<{ tone: "info" | "err" | "ok"; text: string } | null>(null);
  const [authExpired, setAuthExpired] = useState(false);
  const [saving, setSaving] = useState(false);
  const [conflictNote, setConflictNote] = useState(false);

  const defaultInputRef = useRef<HTMLInputElement | null>(null);
  const resultRef = useRef<HTMLParagraphElement | null>(null);
  const pvSeqRef = useRef(0);
  const pvTimerRef = useRef<number | null>(null);
  const savingRef = useRef(false);

  const changedList = useMemo(() => {
    const list: { key: "default" | "formal_override" | "func_override"; label: string; from: string; to: string }[] = [];
    if (draftDefault !== saved.default) {
      list.push({ key: "default", label: "默认路径", from: saved.default, to: draftDefault });
    }
    if (draftFormal !== saved.formal_override) {
      list.push({ key: "formal_override", label: "正式版本单独设置", from: saved.formal_override, to: draftFormal });
    }
    if (draftFunc !== saved.func_override) {
      list.push({ key: "func_override", label: "功能版本单独设置", from: saved.func_override, to: draftFunc });
    }
    return list;
  }, [draftDefault, draftFormal, draftFunc, saved]);

  const isDirty = changedList.length > 0;
  const hasAnyOverride = Boolean(draftFormal.trim() || draftFunc.trim());
  const isConfigured = Boolean(saved.default.trim());

  const runPreview = useCallback(
    async (
      defVal: string,
      formalVal: string,
      funcVal: string,
      batchVal: string,
      opts: { userInitiated: boolean; showBusy?: boolean },
    ) => {
      if (pvTimerRef.current !== null) {
        window.clearTimeout(pvTimerRef.current);
        pvTimerRef.current = null;
      }
      // On untouched initial load with an empty default template, stay calm
      // without firing a doomed 400 preview or painting a red border (§6b).
      if (!opts.userInitiated && !defVal.trim() && !formalVal.trim() && !funcVal.trim()) {
        setPreviewData(null);
        setInvalidMsg("");
        return;
      }
      const mine = ++pvSeqRef.current;
      if (opts.showBusy) setPreviewBusy(true);
      try {
        const resp = await postJSON<PreviewResp>("/api/jfrog/targets/preview", cfg.csrf, {
          default: defVal,
          formal_override: formalVal,
          func_override: funcVal,
          batch: batchVal,
        });
        if (mine !== pvSeqRef.current) return;
        setAuthExpired(false);
        setPreviewData(resp);
        setInvalidMsg("");
        setStatusMsg((prev) => (prev && prev.tone === "err" ? null : prev));
      } catch (e) {
        if (mine !== pvSeqRef.current) return;
        setPreviewData(null);
        if (isAuthError(e)) {
          setAuthExpired(true);
          return;
        }
        const isBad = (e instanceof ApiError && e.status === 400) || errorCode(e) === "bad_request";
        const msg = errorMessage(e) || "模板格式不正确";
        if (isBad) {
          setInvalidMsg(msg);
          setStatusMsg({ tone: "err", text: msg });
        } else {
          setInvalidMsg("");
          setStatusMsg({ tone: "err", text: "预览失败：" + msg });
        }
      } finally {
        if (mine === pvSeqRef.current && opts.showBusy) {
          setPreviewBusy(false);
        }
      }
    },
    [cfg.csrf],
  );

  // Initial preview when a saved path is already configured
  useEffect(() => {
    if (!cfg.isAdmin) return;
    if (cfg.defaultTpl.trim() || cfg.formalOverride.trim() || cfg.funcOverride.trim()) {
      void runPreview(cfg.defaultTpl, cfg.formalOverride, cfg.funcOverride, "B20251125", {
        userInitiated: false,
      });
    }
    return () => {
      if (pvTimerRef.current !== null) window.clearTimeout(pvTimerRef.current);
    };
  }, [cfg.isAdmin, cfg.defaultTpl, cfg.formalOverride, cfg.funcOverride, runPreview]);

  const schedulePreview = useCallback(
    (defVal: string, formalVal: string, funcVal: string, batchVal: string, userInitiated: boolean) => {
      if (pvTimerRef.current !== null) window.clearTimeout(pvTimerRef.current);
      pvTimerRef.current = window.setTimeout(() => {
        void runPreview(defVal, formalVal, funcVal, batchVal, { userInitiated });
      }, 450);
    },
    [runPreview],
  );

  const onEditField = (kind: "default" | "formal" | "func", value: string) => {
    setTouched(true);
    setConflictNote(false);
    const nextDef = kind === "default" ? value : draftDefault;
    const nextFormal = kind === "formal" ? value : draftFormal;
    const nextFunc = kind === "func" ? value : draftFunc;
    if (kind === "default") setDraftDefault(value);
    if (kind === "formal") setDraftFormal(value);
    if (kind === "func") setDraftFunc(value);
    schedulePreview(nextDef, nextFormal, nextFunc, sampleBatch, true);
  };

  const onBlurField = () => {
    setTouched(true);
    if (draftDefault.trim() || draftFormal.trim() || draftFunc.trim() || isDirty) {
      void runPreview(draftDefault, draftFormal, draftFunc, sampleBatch, { userInitiated: true });
    }
  };

  const insertVar = (token: string) => {
    const input = defaultInputRef.current;
    if (!input) return;
    const start = input.selectionStart ?? draftDefault.length;
    const end = input.selectionEnd ?? draftDefault.length;
    const next = draftDefault.slice(0, start) + token + draftDefault.slice(end);
    onEditField("default", next);
    requestAnimationFrame(() => {
      input.focus();
      input.setSelectionRange(start + token.length, start + token.length);
    });
  };

  const handleDiscard = () => {
    setDraftDefault(saved.default);
    setDraftFormal(saved.formal_override);
    setDraftFunc(saved.func_override);
    setConflictNote(false);
    setInvalidMsg("");
    setStatusMsg(null);
    setTouched(false);
    if (saved.default.trim() || saved.formal_override.trim() || saved.func_override.trim()) {
      void runPreview(saved.default, saved.formal_override, saved.func_override, sampleBatch, {
        userInitiated: false,
      });
    } else {
      setPreviewData(null);
    }
    defaultInputRef.current?.focus();
    toast("已放弃修改");
  };

  const handleSave = async () => {
    if (savingRef.current || !isDirty) return;
    savingRef.current = true;
    setTouched(true);
    setSaving(true);
    setStatusMsg(null);
    try {
      const resp = await postJSON<TargetsSnapshot>("/api/jfrog/targets/set", cfg.csrf, {
        default: draftDefault,
        formal_override: draftFormal,
        func_override: draftFunc,
        revision,
      });
      const nextSaved: TargetsSnapshot = {
        default: resp.default || "",
        formal_override: resp.formal_override || "",
        func_override: resp.func_override || "",
        revision: typeof resp.revision === "number" ? resp.revision : revision,
        updated_by: resp.updated_by || "",
        updated_at: resp.updated_at || "",
        updated_via: resp.updated_via || "",
      };
      setSaved(nextSaved);
      if (typeof resp.revision === "number") setRevision(resp.revision);
      setDraftDefault(nextSaved.default);
      setDraftFormal(nextSaved.formal_override);
      setDraftFunc(nextSaved.func_override);
      setConflictNote(false);
      setInvalidMsg("");
      setStatusMsg({ tone: "ok", text: "已生效，只影响之后发起的上传。" });
      toast("JFrog 仓库路径已保存");
      void runPreview(nextSaved.default, nextSaved.formal_override, nextSaved.func_override, sampleBatch, {
        userInitiated: false,
      });
      requestAnimationFrame(() => resultRef.current?.focus());
    } catch (e) {
      if (isAuthError(e)) {
        setAuthExpired(true);
        return;
      }
      const isConflict = (e instanceof ApiError && e.status === 409) || errorCode(e) === "conflict";
      const isBad = (e instanceof ApiError && e.status === 400) || errorCode(e) === "bad_request";
      const msg = errorMessage(e) || "保存失败";
      if (isConflict) {
        setStatusMsg({ tone: "err", text: "保存失败：" + msg });
        try {
          const latest = await postJSON<TargetsSnapshot>("/api/jfrog/targets/get", cfg.csrf, {});
          setSaved({
            default: latest.default || "",
            formal_override: latest.formal_override || "",
            func_override: latest.func_override || "",
            revision: typeof latest.revision === "number" ? latest.revision : revision,
            updated_by: latest.updated_by || "",
            updated_at: latest.updated_at || "",
            updated_via: latest.updated_via || "",
          });
          if (typeof latest.revision === "number") setRevision(latest.revision);
          setConflictNote(true);
          setStatusMsg({
            tone: "err",
            text:
              "保存失败：" +
              msg +
              " 上面「当前生效值」已更新为对方保存的值；你的修改还在输入框里，确认后再点「保存」才会覆盖。",
          });
        } catch {
          // keep conflict message
        }
      } else {
        if (isBad) setInvalidMsg(msg);
        setStatusMsg({ tone: "err", text: "保存失败：" + msg });
      }
      requestAnimationFrame(() => resultRef.current?.focus());
    } finally {
      savingRef.current = false;
      setSaving(false);
    }
  };

  const showInvalid = Boolean(touched && invalidMsg);
  const defaultInvalid = showInvalid && (draftDefault !== saved.default || !isDirty);
  const formalInvalid = showInvalid && draftFormal !== saved.formal_override;
  const funcInvalid = showInvalid && draftFunc !== saved.func_override;

  const updatedText = useMemo(() => {
    const parts: string[] = [];
    if (saved.updated_by) parts.push(saved.updated_by);
    if (saved.updated_at) parts.push(fmtTime(saved.updated_at) || saved.updated_at);
    if (saved.updated_via) parts.push("来源 " + saved.updated_via);
    return parts.join(" · ");
  }, [saved]);

  const adminNameList = useMemo(
    () => cfg.adminNames.map((n) => n.trim()).filter(Boolean),
    [cfg.adminNames],
  );

  const formalOwn = Boolean(draftFormal.trim());
  const funcOwn = Boolean(draftFunc.trim());
  const showBar = cfg.isAdmin && (isDirty || saving);

  return (
    <div>
      <section class="card jf-main" aria-label="JFrog 仓库路径配置">
        <div class="jf-head">
          <div class="jf-head-info">
            <div class="jf-head-top">
              <span
                class="cap"
                data-tone={isDirty ? "pending" : isConfigured ? "sealed" : "pending"}
              >
                <Icon name={isDirty ? "alert" : isConfigured ? "check-circle" : "info"} />
                {isDirty
                  ? `有 ${changedList.length} 处未保存的修改`
                  : isConfigured
                    ? "已配置"
                    : "未配置"}
              </span>
            </div>
            {updatedText && (
              <p class="muted t12 jf-updated" id="cur-updated">
                上次修改：{updatedText}
              </p>
            )}
          </div>
        </div>

        {authExpired && (
          <div class="jf-auth-banner" role="alert">
            <div class="jf-auth-copy">
              <Icon name="lock" />
              <span>当前登录会话已失效，请重新登录后再预览或保存设置。</span>
            </div>
            <a class="btn btn-primary btn-sm" href={loginHref()}>
              重新登录
            </a>
          </div>
        )}

        <div class="jf-current" id="cur-values" aria-live="polite">
          <div class="jf-current-head">
            <span class="jf-section-label">当前生效值</span>
            {cfg.effectSentence && !isDirty && (
              <span class="jf-effect-text" id="cur-effect">
                {cfg.effectSentence}
              </span>
            )}
          </div>
          <div class="jf-cur-grid">
            <div class="jf-cur-item">
              <span class="jf-cur-k">默认路径</span>
              <span class={"mono jf-cur-v" + (saved.default ? "" : " muted")} id="cur-default">
                {saved.default || "（未配置）"}
              </span>
            </div>
            <div class="jf-cur-item">
              <span class="jf-cur-k">正式版本单独设置</span>
              <span
                class={"mono jf-cur-v" + (saved.formal_override ? "" : " muted")}
                id="cur-formal"
              >
                {saved.formal_override || "（空，用默认）"}
              </span>
            </div>
            <div class="jf-cur-item">
              <span class="jf-cur-k">功能版本单独设置</span>
              <span
                class={"mono jf-cur-v" + (saved.func_override ? "" : " muted")}
                id="cur-func"
              >
                {saved.func_override || "（空，用默认）"}
              </span>
            </div>
          </div>

          {!cfg.isAdmin && (
            <div class="jf-ro-notice" id="set-ro-banner">
              <Icon name="lock" />
              <p>
                <b>只有系统管理员可以修改。</b>
                你可以查看当前生效的路径；如需调整，请联系系统管理员
                <span id="set-ro-admin">
                  {adminNameList.length ? " " + adminNameList.join("、") : ""}
                </span>
                。
              </p>
            </div>
          )}
        </div>

        {cfg.isAdmin && (
          <>
            <div class="jf-editor" id="set-form">
              <div class="jf-field-block">
                <div class="jf-label-row">
                  <label for="in-default" class="jf-label">
                    默认路径（正式版本与功能版本共用）
                  </label>
                  <span
                    class="set-unsaved"
                    data-unsaved-for="in-default"
                    hidden={draftDefault === saved.default}
                  >
                    未保存
                  </span>
                </div>
                <span class={"field" + (defaultInvalid ? " is-invalid" : "")}>
                  <input
                    ref={defaultInputRef}
                    type="text"
                    id="in-default"
                    value={draftDefault}
                    placeholder="如 example-repo/{批次}/{类型}/"
                    spellcheck={false}
                    autoComplete="off"
                    aria-invalid={defaultInvalid ? "true" : "false"}
                    aria-describedby="set-vars-note pv-in-default"
                    onInput={(e) =>
                      onEditField("default", (e.currentTarget as HTMLInputElement).value)
                    }
                    onBlur={onBlurField}
                  />
                  <span class="suffix">〈版本文件夹名〉/</span>
                </span>

                <div class="jf-vars-bar">
                  <span class="muted t12">插入变量：</span>
                  <button
                    type="button"
                    class="var-pill"
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => insertVar("{批次}")}
                  >
                    <code>{"{批次}"}</code>批次号
                  </button>
                  <button
                    type="button"
                    class="var-pill"
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => insertVar("{类型}")}
                  >
                    <code>{"{类型}"}</code>正式版本 / 功能版本
                  </button>
                </div>

                <p class="muted t12 jf-helper" id="set-vars-note">
                  仅支持 <code>{"{批次}"}</code> 与 <code>{"{类型}"}</code>，版本文件夹名会自动拼在末尾（无需写{" "}
                  <code>{"{版本号}"}</code>）。
                </p>

                <p class="msg warn jf-collision-warn">
                  默认路径不含 {"{类型}"} 时，正式版本与功能版本若版本文件夹同名会落到同一目录，靠预检拦截兜底（内容不同会被拦下，不会静默覆盖）；需要区分时在路径里加 {"{批次}"} 或 {"{类型}"}。
                </p>

                {previewData && (
                  <div class="set-pv-inline" id="pv-in-default">
                    {!formalOwn && previewData.formal && (
                      <span>
                        <Icon name="chevron" />
                        <span>
                          正式版本 <span class="mono">{previewData.formal.sample_path}</span>
                        </span>
                      </span>
                    )}
                    {!funcOwn && previewData.func && (
                      <span>
                        <Icon name="chevron" />
                        <span>
                          功能版本 <span class="mono">{previewData.func.sample_path}</span>
                        </span>
                      </span>
                    )}
                    {formalOwn && funcOwn && (
                      <span class="muted">两种版本都已单独设置，默认路径当前不生效</span>
                    )}
                  </div>
                )}
              </div>

              <details
                class="jf-adv"
                id="set-adv"
                open={advOpen}
                onToggle={(e) => setAdvOpen((e.currentTarget as HTMLDetailsElement).open)}
              >
                <summary>
                  <span class="jf-adv-title">
                    高级：按类型单独设置
                    <span class="jf-adv-badge" id="adv-state">
                      {hasAnyOverride ? "已启用" : "未启用"}
                    </span>
                  </span>
                  <Icon name="chevron" class="jf-adv-chev" />
                </summary>
                <div class="jf-adv-body">
                  <div class="jf-field-block">
                    <div class="jf-label-row">
                      <label for="in-formal" class="jf-label">
                        正式版本单独设置（留空 = 用默认路径）
                      </label>
                      <span
                        class="set-unsaved"
                        data-unsaved-for="in-formal"
                        hidden={draftFormal === saved.formal_override}
                      >
                        未保存
                      </span>
                    </div>
                    <span class={"field" + (formalInvalid ? " is-invalid" : "")}>
                      <input
                        type="text"
                        id="in-formal"
                        value={draftFormal}
                        placeholder="留空 = 用默认路径"
                        spellcheck={false}
                        autoComplete="off"
                        aria-invalid={formalInvalid ? "true" : "false"}
                        onInput={(e) =>
                          onEditField("formal", (e.currentTarget as HTMLInputElement).value)
                        }
                        onBlur={onBlurField}
                      />
                      <span class="suffix">〈版本文件夹名〉/</span>
                    </span>
                    {previewData?.formal && (
                      <p class="set-pv-inline" id="pv-in-formal">
                        <span>
                          <Icon name="chevron" />
                          <span>
                            {formalOwn ? "展开结果" : "跟随默认"}{" "}
                            <span class="mono">{previewData.formal.sample_path}</span>
                          </span>
                        </span>
                      </p>
                    )}
                  </div>

                  <div class="jf-field-block">
                    <div class="jf-label-row">
                      <label for="in-func" class="jf-label">
                        功能版本单独设置（留空 = 用默认路径）
                      </label>
                      <span
                        class="set-unsaved"
                        data-unsaved-for="in-func"
                        hidden={draftFunc === saved.func_override}
                      >
                        未保存
                      </span>
                    </div>
                    <span class={"field" + (funcInvalid ? " is-invalid" : "")}>
                      <input
                        type="text"
                        id="in-func"
                        value={draftFunc}
                        placeholder="留空 = 用默认路径"
                        spellcheck={false}
                        autoComplete="off"
                        aria-invalid={funcInvalid ? "true" : "false"}
                        onInput={(e) =>
                          onEditField("func", (e.currentTarget as HTMLInputElement).value)
                        }
                        onBlur={onBlurField}
                      />
                      <span class="suffix">〈版本文件夹名〉/</span>
                    </span>
                    {previewData?.func && (
                      <p class="set-pv-inline" id="pv-in-func">
                        <span>
                          <Icon name="chevron" />
                          <span>
                            {funcOwn ? "展开结果" : "跟随默认"}{" "}
                            <span class="mono">{previewData.func.sample_path}</span>
                          </span>
                        </span>
                      </p>
                    )}
                  </div>
                </div>
              </details>
            </div>

            <div class="jf-preview" id="set-preview">
              <div class="jf-preview-head">
                <div class="jf-preview-title">
                  <span class="jf-section-label">实时展开预览</span>
                  <span class="muted t12">由服务端按上传同一套规则展开</span>
                </div>
                <div class="jf-preview-ctrl">
                  <label class="jf-batch-label">
                    <span class="muted t12">示例批次</span>
                    <span class="field jf-batch-field">
                      <input
                        type="text"
                        id="in-batch"
                        value={sampleBatch}
                        spellcheck={false}
                        autoComplete="off"
                        onInput={(e) => {
                          const v = (e.currentTarget as HTMLInputElement).value;
                          setSampleBatch(v);
                          schedulePreview(draftDefault, draftFormal, draftFunc, v, touched);
                        }}
                      />
                    </span>
                  </label>
                  <button
                    type="button"
                    id="btn-preview"
                    class="btn btn-sm btn-ghost"
                    disabled={previewBusy}
                    onClick={() => {
                      setTouched(true);
                      void runPreview(draftDefault, draftFormal, draftFunc, sampleBatch, {
                        userInitiated: true,
                        showBusy: true,
                      });
                    }}
                  >
                    {previewBusy ? "展开中…" : "刷新预览"}
                  </button>
                </div>
              </div>

              <div id="preview-box" class="jf-pv-box" aria-live="polite">
                {previewData && (previewData.formal || previewData.func) ? (
                  <div class="jf-pv-list">
                    {(
                      [
                        ["formal", "正式版本", previewData.formal],
                        ["func", "功能版本", previewData.func],
                      ] as const
                    ).map(
                      ([key, label, item]) =>
                        item && (
                          <div class="jf-pv-card" key={key}>
                            <div class="jf-pv-kind">{label}</div>
                            <div class="jf-pv-rows">
                              <div class="jf-pv-row">
                                <span class="muted t12">模板</span>
                                <HighlightedTemplate tpl={item.template} />
                              </div>
                              <div class="jf-pv-row">
                                <span class="muted t12">样例</span>
                                <span class="mono jf-pv-sample">{item.sample_path}</span>
                              </div>
                            </div>
                          </div>
                        ),
                    )}
                  </div>
                ) : !showInvalid ? (
                  <p class="muted t13 jf-pv-empty">
                    填写默认路径后将在此实时展示服务端展开结果。
                  </p>
                ) : null}
              </div>

              <p
                ref={resultRef}
                tabIndex={-1}
                id="settings-result"
                role={statusMsg?.tone === "err" ? "alert" : "status"}
                class={
                  "msg " +
                  (statusMsg?.tone === "err"
                    ? "err"
                    : statusMsg?.tone === "ok"
                      ? "ok"
                      : "info")
                }
              >
                {statusMsg ? statusMsg.text : ""}
              </p>

              {conflictNote && (
                <p class="msg warn">
                  提示：再次点击下方「保存」将以当前草稿覆盖最新配置。
                </p>
              )}
            </div>
          </>
        )}
      </section>

      {cfg.isAdmin && (
        <div
          class="actionbar glass glass-strong set-bar"
          id="set-bar"
          role="region"
          aria-label="未保存的修改"
          hidden={!showBar}
        >
          <span class="grow t13" id="set-bar-txt" aria-live="polite">
            {invalidMsg ? (
              <>
                <b class="set-bar-why">路径有误，修正后才能保存</b>
                <span class="muted">：{invalidMsg}</span>
              </>
            ) : (
              <>
                <b>有 {changedList.length} 处未保存的修改</b>
                {changedList.length === 1 && (
                  <span class="muted">
                    ：{changedList[0].label} {changedList[0].from || "（空）"} →{" "}
                    <span class="mono">{changedList[0].to || "（空）"}</span>
                  </span>
                )}
                {conflictNote && (
                  <span class="muted">（对方的修改已在上面「当前生效值」里，再点「保存」才会覆盖）</span>
                )}
              </>
            )}
          </span>
          <button
            type="button"
            id="btn-discard"
            class="btn"
            disabled={saving}
            onClick={handleDiscard}
          >
            放弃修改
          </button>
          <button
            type="button"
            id="btn-save"
            class={"btn " + (authExpired ? "" : "btn-primary")}
            disabled={saving || !isDirty || Boolean(invalidMsg)}
            onClick={() => void handleSave()}
          >
            {saving ? "保存中…" : "保存"}
          </button>
        </div>
      )}
    </div>
  );
}

const mount = document.getElementById("jfrog-settings-app");
if (mount) {
  const s = (
    window as unknown as {
      __VR_SETTINGS__?: { csrf?: string; revision?: number; adminNames?: string[] };
    }
  ).__VR_SETTINGS__ || {};
  const d = mount.dataset;
  const cfg: InitialConfig = {
    csrf: s.csrf || "",
    revision: typeof s.revision === "number" ? s.revision : 0,
    isAdmin: d.admin === "true",
    adminNames: Array.isArray(s.adminNames) ? s.adminNames : [],
    defaultTpl: d.default || "",
    formalOverride: d.formal || "",
    funcOverride: d.func || "",
    updatedBy: d.updatedBy || "",
    updatedAt: d.updatedAt || "",
    updatedVia: d.updatedVia || "",
    effectSentence: d.effect || "",
  };
  mount.textContent = "";
  render(<JFrogSettingsApp cfg={cfg} />, mount);
}
