// Redesign v2 visual pass: 空间管理 (/settings/space).
//
// Follows docs/design-system.md:
// - Single primary workspace card (.sp-main): storage meter + inline GB
//   suffix limit editor + recalibrate in header, 4-column metric strip,
//   filterable multi-select batch list with server-driven delete-preview
//   (F4 contract §5.2: never computes sizes client-side).
// - Collapsible Trash (.sp-trash) and Archive (.sp-archive) sections below
//   with item count pills (default collapsed per §3).
// - All five states covered: skeleton loading, error + retry, 401 auth
//   recovery via isAuthError, empty states, and normal.
// - Read-only manager view hides admin-only controls (§6b).

import { render } from "preact";
import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { ApiError, errorCode, errorMessage, isAuthError, postJSON } from "../lib/api";
import { fmtBytes } from "../lib/format";
import { Icon } from "../lib/icons";
import { toast } from "../lib/vr";
import type {
  BatchBlockedItem,
  Blocker,
  DeletePreviewResp,
  DeletePreviewRow,
  OutcomeState,
  SpaceArchive,
  SpaceBatch,
  SpaceConfig,
  SpaceLayer,
  SpaceStatus,
  TrashItem,
  TrashListResp,
} from "./types";

type VRCBridge = {
  esc: (s: unknown) => string;
  fmtTime: (t?: string) => string;
  fmtTimeCard: (t?: string) => string;
  confirm: (opts: Record<string, unknown>) => Promise<unknown>;
  isDeleteRefusal: (e: unknown) => boolean;
  refreshChrome?: () => void;
};

const win = window as unknown as { VRC?: VRCBridge };
const vrc = (): VRCBridge => win.VRC ?? ({} as VRCBridge);

const GIB = 1073741824;
const SEAL_TEXT: Record<string, string> = { sealed: "已封版", unsealed: "未封版", sealing: "封版中", abnormal: "封版异常" };
const SEAL_TONE: Record<string, string> = { sealed: "sealed", unsealed: "pending", sealing: "progress", abnormal: "danger" };

function baseName(rel: string): string {
  const parts = String(rel).split("/");
  return parts[parts.length - 1] || rel;
}

function fmtGB(bytes: number): string {
  const n = Number(bytes) || 0;
  if (n <= 0) return "0";
  const g = n / GIB;
  if (g < 0.01) return "< 0.01";
  return g >= 100 ? String(Math.round(g)) : g.toFixed(2);
}

function rowBlockers(row: DeletePreviewRow | undefined | null): Blocker[] {
  if (!row) return [];
  if (row.blockers && row.blockers.length) return row.blockers;
  if (row.blocker) return [{ code: "delete_blocked", text: row.blocker }];
  return [];
}

function isDeleteRefusal(e: unknown): boolean {
  const c = errorCode(e);
  return ["delete_blocked", "conflict", "production", "publishing", "remote_not_empty", "remote_unknown"].includes(c) ||
    Boolean(vrc().isDeleteRefusal?.(e));
}

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname || "/settings/space");
}

function sortLayers(layers: SpaceLayer[] | undefined): SpaceLayer[] {
  return (layers ?? []).slice().sort((a, b) => (a.name === "正式版本" ? 0 : 1) - (b.name === "正式版本" ? 0 : 1));
}

function UsageMeter(props: {
  status: SpaceStatus | null;
  isAdmin: boolean;
  authExpired: boolean;
  onSaveLimit: (gb: number | null) => Promise<boolean>;
}) {
  const [editing, setEditing] = useState(false);
  const [raw, setRaw] = useState("");
  const [invalid, setInvalid] = useState(false);
  const [saving, setSaving] = useState(false);
  const st = props.status;

  const openEdit = () => {
    setRaw(st?.limit_set && st.limit > 0 ? String(Math.round((st.limit / GIB) * 100) / 100) : "");
    setInvalid(false);
    setEditing(true);
  };

  const submit = async () => {
    if (saving) return;
    const t = raw.trim();
    const gb = t === "" ? null : Number(t);
    if (t !== "" && !(typeof gb === "number" && gb > 0 && Number.isFinite(gb))) {
      setInvalid(true);
      toast("上限要填正数（GB），或留空清除", { error: true });
      return;
    }
    setSaving(true);
    try {
      if (await props.onSaveLimit(gb)) {
        setEditing(false);
        setInvalid(false);
      }
    } finally {
      setSaving(false);
    }
  };

  const clearLimit = async () => {
    if (saving) return;
    setSaving(true);
    try {
      if (await props.onSaveLimit(null)) {
        setEditing(false);
        setRaw("");
        setInvalid(false);
      }
    } finally {
      setSaving(false);
    }
  };

  if (editing && props.isAdmin) {
    return (
      <div class="sp-limit-form">
        <label class={"field sp-limit-field" + (invalid ? " is-invalid" : "")}>
          <input
            type="text"
            id="limit-input"
            inputMode="decimal"
            autoFocus
            aria-label="存储上限（GB）"
            placeholder="留空不限"
            value={raw}
            onInput={(e) => { setRaw(e.currentTarget.value); setInvalid(false); }}
            onKeyDown={(e) => {
              if (e.key === "Enter") void submit();
              if (e.key === "Escape") setEditing(false);
            }}
          />
          <span class="suffix">GB</span>
        </label>
        <button type="button" class={props.authExpired ? "btn btn-sm" : "btn btn-sm btn-primary"} id="btn-limit-save" disabled={saving} onClick={() => void submit()}>
          {saving ? "保存中…" : "保存"}
        </button>
        {st?.limit_set && (
          <button type="button" class="btn btn-sm btn-ghost" id="btn-limit-clear" disabled={saving} onClick={() => void clearLimit()}>
            清除上限
          </button>
        )}
        <button type="button" class="btn btn-sm btn-ghost" disabled={saving} onClick={() => setEditing(false)}>取消</button>
      </div>
    );
  }

  const pct = st?.limit_set && st.limit > 0 ? Math.min(100, (st.used / st.limit) * 100) : 0;
  const tone = st?.alert === "over" ? "danger" : st?.alert === "warn" ? "pending" : "primary";
  return (
    <div class="sp-meter" data-tone={tone}>
      <div class="sp-meter-text" id="space-numbers">
        {!st ? (
          <span class="muted">正在读取用量…</span>
        ) : st.limit_set ? (
          <>已用 <b>{fmtBytes(st.used)}</b><span class="muted"> / 上限 {fmtBytes(st.limit)}</span></>
        ) : (
          <>已用 <b>{fmtBytes(st.used)}</b><span class="muted">（未设上限）</span></>
        )}
      </div>
      {st?.limit_set && (
        <div
          class="sp-meter-track"
          id="space-bar"
          role="meter"
          aria-label="已用占上限比例"
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={Math.round(pct)}
        >
          <div class="sp-meter-fill" style={{ width: Math.max(pct, st.used > 0 ? 1.5 : 0) + "%" }} />
        </div>
      )}
      {props.isAdmin && st && (
        <button type="button" class="btn btn-sm btn-ghost sp-meter-edit-btn" id="btn-edit-limit" onClick={openEdit}>
          {st.limit_set ? "调整上限" : "设置上限"}
        </button>
      )}
    </div>
  );
}

function OutcomeBox(props: {
  outcome: OutcomeState;
  authExpired: boolean;
  nameOf: (rel: string) => string;
  onClose: () => void;
  onDropBlocked: (blocked: BatchBlockedItem[], rest: string[]) => void;
}) {
  const o = props.outcome;
  if (o.kind === "none") return null;
  const tone =
    o.kind === "restored" ? "sealed"
      : o.kind === "results" ? (o.anyFail ? "pending" : "sealed")
      : o.kind === "notice" ? "pending"
      : "danger";

  return (
    <div class="sp-outcome-wrap" id="delete-outcome" aria-live="polite">
      <div class="card outcome" data-kind={o.kind} data-tone={tone}>
        <div class="row">
          <b class="grow">
            {o.kind === "results" ? "删除结果"
              : o.kind === "batch_blocked" ? "以下 " + o.blocked.length + " 项刚刚变为不可删除，整批未删除"
              : o.kind === "layer_blocked" ? "类型层「" + o.name + "」现在不能删除"
              : o.title}
          </b>
          <button type="button" class="btn btn-sm btn-ghost btn-icon" data-outcome-close aria-label="关闭结果" onClick={props.onClose}>
            <Icon name="close" class="i-sm" />
          </button>
        </div>
        {o.kind === "notice" && (
          <ul class="outcome-rows">
            {o.rows.map((r, i) => (
              <li key={i}><span class="o-name">{r.name}</span><span class="o-why">{r.why}</span></li>
            ))}
          </ul>
        )}
        {o.kind === "results" && (
          <ul class="outcome-rows">
            {o.rows.map((r) => (
              <li key={r.rel} data-rel={r.rel} data-ok={r.ok ? "1" : "0"}>
                <span class="o-name">{r.name}</span>
                {r.ok ? (
                  <span class="cap" data-tone="sealed"><Icon name="check" class="i-sm" />已移入回收区</span>
                ) : (
                  <><span class="cap" data-tone="danger"><Icon name="close" class="i-sm" />未删除</span><span class="o-why">{r.why}</span></>
                )}
              </li>
            ))}
          </ul>
        )}
        {o.kind === "batch_blocked" && (
          <>
            <ul class="outcome-rows">
              {o.blocked.map((b) => (
                <li key={b.path} data-rel={b.path}>
                  <span class="o-name">{props.nameOf(b.path)}</span>
                  <span class="o-why">{b.reason}</span>
                </li>
              ))}
            </ul>
            {o.rest.length ? (
              <div class="row row-wrap outcome-acts">
                <button type="button" class={props.authExpired ? "btn btn-sm" : "btn btn-sm btn-primary"} data-drop-blocked onClick={() => props.onDropBlocked(o.blocked, o.rest)}>
                  去掉这 {o.blocked.length} 项后继续删除其余
                </button>
                <span class="muted t13">其余 {o.rest.length} 项会重新计算并再次确认，需要重新输入确认文字。</span>
              </div>
            ) : (
              <p class="muted t13">所选批次当前都不能删除，什么也没有删。</p>
            )}
          </>
        )}
        {o.kind === "layer_blocked" && (
          <div class="blockers">
            <ul>
              {o.blockers.map((b, i) => (
                <li key={i} data-code={b.code || ""}><Icon name="alert" class="i-sm" /><span>{b.text}</span></li>
              ))}
            </ul>
          </div>
        )}
        {o.kind === "error" && <p class="o-why">{o.text}</p>}
      </div>
    </div>
  );
}

function TrashSection(props: {
  items: TrashItem[] | null;
  retentionDays: number;
  isAdmin: boolean;
  onRestore: (session: string, rel: string) => Promise<void>;
  onRelease: (item: TrashItem) => Promise<void>;
  onEmpty: () => Promise<void>;
}) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  const items = props.items ?? [];

  const runRestore = async (it: TrashItem) => {
    setBusy((b) => ({ ...b, [it.session]: true }));
    try { await props.onRestore(it.session, it.rel); } finally { setBusy((b) => ({ ...b, [it.session]: false })); }
  };

  return (
    <section class="card section sp-trash" id="trash-table" data-open={open ? "1" : "0"}>
      <div class="sp-fold-bar">
        <button type="button" class="sp-fold-head" aria-expanded={open} onClick={() => setOpen(!open)}>
          <Icon name="chevron" class="i-sm sp-chev" />
          <span class="sp-fold-title">回收区</span>
          <span class="sp-count">{!props.items ? "…" : items.length ? items.length : "空"}</span>
          <span class="sp-fold-hint">
            删除内容保留 {props.retentionDays} 天后自动清除（不计入用量，清空后释放磁盘空间）
          </span>
        </button>
        {props.isAdmin && items.length > 0 && (
          <button type="button" class="btn btn-sm btn-del sp-fold-act" id="btn-empty-trash" onClick={() => void props.onEmpty()}>
            清空回收区…
          </button>
        )}
      </div>
      {open && (
        <div class="sp-fold-body" id="trash-rows">
          {!props.items ? (
            <div class="sp-skeleton" aria-hidden="true"><i /><i /></div>
          ) : !items.length ? (
            <div class="sp-blank sp-blank-compact">
              <span class="sp-blank-art" data-tone="idle"><Icon name="trash" /></span>
              <h3>回收区是空的</h3>
              <p>删除的文件、文件夹和被替换的旧文件会先保留在这里。</p>
            </div>
          ) : (
            <table class="sp-table">
              <thead>
                <tr>
                  <th>内容</th>
                  <th class="num sp-col-size">大小</th>
                  <th class="sp-col-time">删除时间</th>
                  <th class="sp-col-act"><span class="sr-only">操作</span></th>
                </tr>
              </thead>
              <tbody>
                {items.map((it) => (
                  <tr class="sp-trow" key={it.session}>
                    <td>
                      <div class="sp-name-cell">
                        <span class="sp-ficon" data-tone={it.is_dir ? "folder" : "other"}>
                          <Icon name={it.is_dir ? "folder" : "file"} />
                        </span>
                        <div class="sp-name-text">
                          <span class="sp-name-main" title={it.rel}>{it.rel}</span>
                          <span class="sp-name-sub">
                            {it.note && <span class="sp-badge">{it.note}</span>}
                            {it.deleted_by && <span>{it.deleted_by}</span>}
                            <span class="sp-sub-mobile">{fmtBytes(it.size)}</span>
                          </span>
                        </div>
                      </div>
                    </td>
                    <td class="num sp-col-size">{fmtBytes(it.size)}</td>
                    <td class="sp-col-time">{it.deleted_at || ""}</td>
                    <td class="sp-col-act">
                      {props.isAdmin && (
                        <div class="sp-acts">
                          <button
                            type="button"
                            class="btn btn-sm btn-tinted"
                            data-restore={it.session}
                            disabled={!!busy[it.session]}
                            onClick={() => void runRestore(it)}
                          >
                            <Icon name="restore" class="i-sm" />恢复
                          </button>
                          <button
                            type="button"
                            class="btn btn-sm btn-del btn-icon"
                            data-release={it.session}
                            title="立即释放空间"
                            aria-label={"立即释放 " + baseName(it.rel)}
                            onClick={() => void props.onRelease(it)}
                          >
                            <Icon name="trash" class="i-sm" />
                          </button>
                        </div>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
    </section>
  );
}

function ArchiveSection(props: {
  archives: SpaceArchive[];
  isAdmin: boolean;
  onRestore: (session: string, rel: string) => Promise<void>;
}) {
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  if (!props.archives.length) return null;

  const runRestore = async (a: SpaceArchive) => {
    setBusy((b) => ({ ...b, [a.trash_session]: true }));
    try { await props.onRestore(a.trash_session, a.rel); } finally { setBusy((b) => ({ ...b, [a.trash_session]: false })); }
  };

  return (
    <section class="card section sp-archive" id="archive-wrap" data-open={open ? "1" : "0"}>
      <button type="button" class="sp-fold-head" aria-expanded={open} onClick={() => setOpen(!open)}>
        <Icon name="chevron" class="i-sm sp-chev" />
        <span class="sp-fold-title">已删除的归档记录</span>
        <span class="sp-count">{props.archives.length}</span>
        <span class="sp-fold-hint">已删除批次或类型层的封版归档记录</span>
      </button>
      {open && (
        <div class="sp-fold-body" id="archive-rows">
          <table class="sp-table">
            <thead>
              <tr>
                <th>位置</th>
                <th class="num sp-col-size">大小</th>
                <th class="sp-col-time">删除时间</th>
                <th class="sp-col-act"><span class="sr-only">操作</span></th>
              </tr>
            </thead>
            <tbody>
              {props.archives.map((a) => (
                <tr class="sp-trow" key={a.trash_session}>
                  <td>
                    <div class="sp-name-cell">
                      <span class="sp-ficon" data-tone="folder"><Icon name="folder" /></span>
                      <div class="sp-name-text">
                        <span class="sp-name-main" title={a.rel}>{a.rel}</span>
                        <span class="sp-name-sub">
                          <span class="sp-badge">{a.kind === "batch" ? "整批删除" : a.kind === "project" ? "整个项目删除" : "整层删除"}</span>
                          {a.deleted_by?.name && <span>{a.deleted_by.name}</span>}
                        </span>
                      </div>
                    </div>
                  </td>
                  <td class="num sp-col-size">{fmtBytes(a.size)}</td>
                  <td class="sp-col-time">{vrc().fmtTime?.(a.deleted_at) || a.deleted_at || ""}</td>
                  <td class="sp-col-act">
                    {props.isAdmin && (
                      <button
                        type="button"
                        class="btn btn-sm btn-tinted"
                        data-restore={a.trash_session}
                        disabled={!!busy[a.trash_session]}
                        onClick={() => void runRestore(a)}
                      >
                        <Icon name="restore" class="i-sm" />恢复
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

function SpaceApp({ cfg }: { cfg: SpaceConfig }) {
  const [status, setStatus] = useState<SpaceStatus | null>(null);
  const [loadErr, setLoadErr] = useState("");
  const [authExpired, setAuthExpired] = useState(false);
  const [trash, setTrash] = useState<TrashItem[] | null>(null);
  const [blockedOf, setBlockedOf] = useState<Record<string, Blocker[]>>({});
  const [selected, setSelected] = useState<Record<string, boolean>>({});
  const [preview, setPreview] = useState<DeletePreviewResp | null>(null);
  const [previewKey, setPreviewKey] = useState("");
  const [previewErr, setPreviewErr] = useState("");
  const [outcome, setOutcome] = useState<OutcomeState>({ kind: "none" });
  const [filterQ, setFilterQ] = useState("");
  const [calibrating, setCalibrating] = useState(false);
  const [flowBusy, setFlowBusy] = useState(false);

  const loadedOnce = useRef(false);
  const previewSeq = useRef(0);
  const previewTimer = useRef<number | null>(null);
  const trashKindsRef = useRef<Record<string, string>>({});
  const batchesRef = useRef<SpaceBatch[]>([]);
  const flowBusyRef = useRef(false);
  const calibratingRef = useRef(false);
  const layerBusyRef = useRef(false);

  const batches = status?.batches ?? [];
  batchesRef.current = batches;

  const selectedList = batches.map((b) => b.rel).filter((r) => selected[r]);
  const selectedKey = selectedList.join("\n");

  const nameOf = useCallback((rel: string) => {
    const b = batchesRef.current.find((x) => x.rel === rel);
    return b ? b.project + " / " + b.batch : rel;
  }, []);

  const fetchPreview = useCallback(async (rels: string[]) => {
    if (!cfg.isAdmin || !rels.length) {
      setPreview(null);
      setPreviewKey("");
      setPreviewErr("");
      return null;
    }
    const key = rels.join("\n");
    const seq = ++previewSeq.current;
    try {
      const p = await postJSON<DeletePreviewResp>("/api/space/delete-preview", cfg.csrf, { batches: rels });
      if (seq !== previewSeq.current) return null;
      const dropped: DeletePreviewRow[] = [];
      const nextBlocked: Record<string, Blocker[]> = {};
      (p.batches ?? []).forEach((row) => {
        const list = rowBlockers(row);
        if (list.length) {
          nextBlocked[row.rel] = list;
          dropped.push(row);
        }
      });
      if (dropped.length) {
        setBlockedOf((prev) => ({ ...prev, ...nextBlocked }));
        setSelected((prev) => {
          const copy = { ...prev };
          dropped.forEach((d) => { delete copy[d.rel]; });
          return copy;
        });
        setOutcome({
          kind: "notice",
          title: "以下 " + dropped.length + " 项刚刚变为不可删除，已从所选中去掉",
          rows: dropped.map((r) => ({
            name: r.name || baseName(r.rel),
            why: rowBlockers(r).map((b) => b.text).join("；"),
          })),
        });
        setPreview(null);
        setPreviewKey("");
        return null;
      }
      setPreview(p);
      setPreviewKey(key);
      setPreviewErr("");
      return p;
    } catch (e) {
      if (seq !== previewSeq.current) return null;
      if (isAuthError(e)) setAuthExpired(true);
      setPreview(null);
      setPreviewErr("读取清理预览失败：" + errorMessage(e));
      return null;
    }
  }, [cfg.csrf, cfg.isAdmin]);

  const refreshAllBlocked = useCallback(async (list: SpaceBatch[]) => {
    if (!cfg.isAdmin || !list.length) return;
    try {
      const p = await postJSON<DeletePreviewResp>("/api/space/delete-preview", cfg.csrf, { batches: list.map((b) => b.rel) });
      const map: Record<string, Blocker[]> = {};
      (p.batches ?? []).forEach((row) => {
        const blk = rowBlockers(row);
        if (blk.length) map[row.rel] = blk;
      });
      setBlockedOf(map);
      setSelected((prev) => {
        const copy = { ...prev };
        Object.keys(map).forEach((r) => { delete copy[r]; });
        return copy;
      });
    } catch {
      // Rows remain selectable; real delete still enforces blockers.
    }
  }, [cfg.csrf, cfg.isAdmin]);

  const load = useCallback(async () => {
    if (loadedOnce.current) vrc().refreshChrome?.();
    loadedOnce.current = true;
    setLoadErr("");
    try {
      const st = await postJSON<SpaceStatus>("/api/space/status", cfg.csrf, {});
      setStatus(st);
      setAuthExpired(false);
      const kinds: Record<string, string> = {};
      (st.archives ?? []).forEach((a) => { kinds[a.trash_session] = a.kind; });
      trashKindsRef.current = kinds;
      const present = new Set((st.batches ?? []).map((b) => b.rel));
      setSelected((prev) => {
        const next: Record<string, boolean> = {};
        Object.keys(prev).forEach((k) => { if (prev[k] && present.has(k)) next[k] = true; });
        return next;
      });
      void refreshAllBlocked(st.batches ?? []);
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      setLoadErr(errorMessage(e) || "读取空间状态失败");
    }
    try {
      const tr = await postJSON<TrashListResp>("/api/trash/list", cfg.csrf, {});
      setTrash(tr.items ?? []);
    } catch {
      setTrash([]);
    }
  }, [cfg.csrf, refreshAllBlocked]);

  useEffect(() => { void load(); }, [load]);

  useEffect(() => {
    if (previewTimer.current !== null) window.clearTimeout(previewTimer.current);
    setPreview(null);
    setPreviewKey("");
    setPreviewErr("");
    if (!selectedList.length) return;
    const rels = selectedList.slice();
    previewTimer.current = window.setTimeout(() => { void fetchPreview(rels); }, 180);
    return () => { if (previewTimer.current !== null) window.clearTimeout(previewTimer.current); };
  }, [selectedKey, fetchPreview]);

  const runDeleteFlow = async (rels: string[]): Promise<void> => {
    if (!cfg.isAdmin || !rels.length || flowBusyRef.current) return;
    flowBusyRef.current = true;
    setFlowBusy(true);
    try {
      let current = rels.slice();
      for (;;) {
        const p = await postJSON<DeletePreviewResp>("/api/space/delete-preview", cfg.csrf, { batches: current });
        const okRows: DeletePreviewRow[] = [];
        const blockedRows: DeletePreviewRow[] = [];
        (p.batches ?? []).forEach((row) => {
          const blk = rowBlockers(row);
          if (blk.length) {
            blockedRows.push(row);
          } else {
            okRows.push(row);
          }
        });
        if (blockedRows.length) {
          const addBlk: Record<string, Blocker[]> = {};
          blockedRows.forEach((r) => { addBlk[r.rel] = rowBlockers(r); });
          setBlockedOf((prev) => ({ ...prev, ...addBlk }));
          setSelected((prev) => {
            const copy = { ...prev };
            blockedRows.forEach((r) => { delete copy[r.rel]; });
            return copy;
          });
          setOutcome({
            kind: "notice",
            title: "以下 " + blockedRows.length + " 项刚刚变为不可删除，已从所选中去掉",
            rows: blockedRows.map((r) => ({ name: r.name || baseName(r.rel), why: rowBlockers(r).map((b) => b.text).join("；") })),
          });
          if (!okRows.length) return;
          current = okRows.map((r) => r.rel);
          continue;
        }

        const single = okRows.length === 1;
        const first = okRows[0]!;
        const confirmTarget = single ? (first.name || baseName(first.rel)) : "删除";
        const days = first.trash_retention_days;
        const hasSealed = okRows.some((r) => (r.sealed_layers ?? 0) > 0);
        const restoreNote = okRows.find((r) => (r.sealed_layers ?? 0) > 0 && r.restore_note)?.restore_note || first.restore_note || "";
        const esc = vrc().esc ?? ((x: unknown) => String(x));
        const bodyHtml = '<ul class="del-list">' + okRows.map((r) =>
          '<li><span class="d-name">' + esc(r.name || baseName(r.rel)) + '</span><span class="muted">' + esc(r.rel) + '</span>' +
          '<span class="num">' + esc(fmtBytes(r.size_bytes ?? 0)) + '</span>' +
          (r.sealed_layers ? '<span class="cap" data-tone="sealed">含 ' + r.sealed_layers + ' 个已封版类型层</span>' : '') + '</li>',
        ).join("") + '</ul>';

        const yes = await vrc().confirm({
          title: single ? "删除批次「" + confirmTarget + "」？" : "删除所选的 " + okRows.length + " 个批次？",
          level: 3,
          bodyHtml,
          cons: [
            "删除后可释放上限额度 " + fmtGB(p.total_bytes) + " GB；磁盘空间要清空回收区后才释放",
            "JFrog 上已上传的内容不受影响",
            (days ? "回收区保留 " + days + " 天，期间可以恢复。" : "删除后先进回收区，期间可以恢复。") +
              (hasSealed && restoreNote ? restoreNote + "。" : ""),
          ],
          confirmText: single ? "删除批次" : "删除 " + okRows.length + " 个批次",
          danger: true,
          requireText: confirmTarget,
        });
        if (!yes) return;

        const relsNow = okRows.map((r) => r.rel);
        try {
          const resp = await postJSON<{ results?: Record<string, string> }>("/api/space/delete-batches", cfg.csrf, {
            batches: relsNow,
            confirm: confirmTarget,
          });
          setSelected((prev) => {
            const copy = { ...prev };
            relsNow.forEach((r) => { delete copy[r]; });
            return copy;
          });
          const resMap = resp.results ?? {};
          const keys = relsNow.filter((r) => r in resMap).concat(Object.keys(resMap).filter((k) => !relsNow.includes(k)));
          const rows = keys.map((r) => ({ rel: r, name: nameOf(r), ok: resMap[r] === "ok", why: resMap[r] === "ok" ? "" : (resMap[r] ?? "") }));
          setOutcome({ kind: "results", anyFail: rows.some((x) => !x.ok), rows });
          toast("删除已完成，逐项结果见「批次」上方");
          void load();
        } catch (e) {
          if (isAuthError(e)) { setAuthExpired(true); toast("登录已过期", { error: true }); return; }
          const c = errorCode(e);
          if (c === "batch_blocked") {
            const blocked = (e instanceof ApiError ? (e.body as { blocked?: BatchBlockedItem[] } | null)?.blocked : undefined) ?? [];
            const badSet = new Set(blocked.map((b) => b.path));
            const rest = relsNow.filter((r) => !badSet.has(r));
            if (!rest.length) {
              const blkMap: Record<string, Blocker[]> = {};
              blocked.forEach((b) => { blkMap[b.path] = [{ code: "delete_blocked", text: b.reason }]; });
              setBlockedOf((prev) => ({ ...prev, ...blkMap }));
              setSelected((prev) => {
                const copy = { ...prev };
                blocked.forEach((b) => { delete copy[b.path]; });
                return copy;
              });
            }
            setOutcome({ kind: "batch_blocked", blocked, rest });
            return;
          }
          if (isDeleteRefusal(e)) { setOutcome({ kind: "error", title: "现在不能删除", text: errorMessage(e) }); return; }
          if (c === "confirm_mismatch") { setOutcome({ kind: "error", title: "确认文字不一致，未删除", text: errorMessage(e) }); return; }
          setOutcome({ kind: "error", title: "删除失败", text: errorMessage(e) });
        }
        return;
      }
    } catch (e) {
      if (isAuthError(e)) { setAuthExpired(true); toast("登录已过期", { error: true }); return; }
      setOutcome({ kind: "error", title: "读取清理预览失败", text: errorMessage(e) });
    } finally {
      flowBusyRef.current = false;
      setFlowBusy(false);
    }
  };

  const deleteLayer = async (layer: SpaceLayer) => {
    if (!cfg.isAdmin || layerBusyRef.current) return;
    layerBusyRef.current = true;
    try {
      try {
        const p = await postJSON<DeletePreviewResp>("/api/space/delete-preview", cfg.csrf, { batches: [layer.rel] });
        const row = (p.batches ?? []).find((r) => r.rel === layer.rel);
        const list = rowBlockers(row);
        if (list.length) {
          setOutcome({ kind: "layer_blocked", name: layer.name, blockers: list });
          return;
        }
      } catch (e) {
        if (isAuthError(e)) { setAuthExpired(true); toast("登录已过期", { error: true }); return; }
      }
      const yes = await vrc().confirm({
        title: "删除类型层「" + layer.name + "」？",
        level: 3,
        cons: [
          "整层移入回收区（保留期过后物理删除）；恢复后类型层为未封版，封版记录保留在历史中。",
          "已封版的类型层也可以这样删：封版记录归档，JFrog 上已上传的内容不受影响。",
          "删除后可释放上限额度；磁盘空间要清空回收区后才释放。",
        ],
        confirmText: "删除本层",
        danger: true,
        requireText: layer.name,
      });
      if (!yes) return;
      try {
        await postJSON("/api/space/delete-layer", cfg.csrf, { path: layer.rel, confirm: layer.name });
        setOutcome({ kind: "results", anyFail: false, rows: [{ rel: layer.rel, name: layer.rel, ok: true, why: "" }] });
        toast("已移入回收区");
        void load();
      } catch (e) {
        if (isAuthError(e)) { setAuthExpired(true); toast("登录已过期", { error: true }); return; }
        if (isDeleteRefusal(e)) {
          setOutcome({ kind: "results", anyFail: true, rows: [{ rel: layer.rel, name: layer.rel, ok: false, why: errorMessage(e) }] });
          return;
        }
        if (errorCode(e) === "confirm_mismatch") { setOutcome({ kind: "error", title: "确认文字不一致，未删除", text: errorMessage(e) }); return; }
        setOutcome({ kind: "error", title: "删除类型层失败", text: errorMessage(e) });
      }
    } finally {
      layerBusyRef.current = false;
    }
  };

  const saveLimit = async (gb: number | null): Promise<boolean> => {
    try {
      const resp = await postJSON<{ below_usage?: boolean }>("/api/space/limit", cfg.csrf, { limit_gb: gb });
      if (gb === null) {
        toast("已清除存储上限");
      } else if (resp.below_usage) {
        toast("已保存上限；新上限低于当前用量，新上传将被拒绝");
      } else {
        toast("存储上限已保存为 " + gb + " GB");
      }
      void load();
      return true;
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast("保存上限失败：" + errorMessage(e), { error: true });
      return false;
    }
  };

  const recalibrate = async () => {
    if (calibratingRef.current) return;
    calibratingRef.current = true;
    setCalibrating(true);
    try {
      await postJSON("/api/space/recalibrate", cfg.csrf, {});
      toast("已完成用量校准");
      void load();
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast("校准失败：" + errorMessage(e), { error: true });
    } finally {
      calibratingRef.current = false;
      setCalibrating(false);
    }
  };

  const emptyTrash = async () => {
    const yes = await vrc().confirm({
      title: "清空回收区？",
      level: 3,
      cons: ["回收区里的全部内容会被物理删除，无法恢复。", "清空后磁盘空间才真正释放（回收区本就不计入用量）。"],
      confirmText: "清空回收区",
      danger: true,
      requireText: "删除",
    });
    if (!yes) return;
    try {
      const resp = await postJSON<{ emptied?: number; busy?: boolean; message?: string }>("/api/trash/empty", cfg.csrf, { confirm: "删除" });
      toast("已清空回收区（" + (resp.emptied ?? 0) + " 项）" + (resp.busy && resp.message ? "；" + resp.message : ""));
      void load();
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast("清空失败：" + errorMessage(e), { error: true });
    }
  };

  const restoreItem = async (session: string, rel: string) => {
    try {
      const resp = await postJSON<{ restored?: string }>("/api/trash/restore", cfg.csrf, { session });
      const kind = trashKindsRef.current[session];
      const title = kind
        ? "已恢复「" + (resp.restored || rel) + "」：回到原位置，其下类型层为未封版（封版记录保留在历史中）。"
        : "已恢复「" + (resp.restored || rel) + "」：回到原位置。";
      setOutcome({ kind: "restored", title });
      toast(kind ? "已恢复（类型层为未封版）" : "已恢复");
      void load();
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast("恢复失败：" + errorMessage(e), { error: true });
    }
  };

  const releaseItem = async (it: TrashItem) => {
    const base = baseName(it.rel);
    const yes = await vrc().confirm({
      title: "立即释放「" + base + "」？",
      level: 3,
      cons: [
        "这一项会被物理删除，之后不能再恢复。",
        "释放 " + fmtBytes(it.size || 0) + " 磁盘空间。",
        "只删本站回收区，JFrog 上的文件不受影响。",
      ],
      confirmText: "立即释放",
      danger: true,
      requireText: base,
    });
    if (!yes) return;
    try {
      await postJSON("/api/trash/release", cfg.csrf, { session: it.session, confirm: base });
      toast("已释放：" + base);
      void load();
    } catch (e) {
      if (isAuthError(e)) setAuthExpired(true);
      toast("释放失败：" + errorMessage(e), { error: true });
    }
  };

  const q = filterQ.trim().toLowerCase();
  const visibleBatches = q
    ? batches.filter((b) => (b.project + "/" + b.batch).toLowerCase().includes(q))
    : batches;

  const alerts: Array<{ tone: string; text: string }> = [];
  if (status) {
    if (status.disk_unknown) {
      alerts.push({ tone: "pending", text: "暂时无法确认磁盘空间，请联系系统管理员。新的上传可能会被暂时拒绝。" });
    } else if (status.low_space) {
      alerts.push({
        tone: "pending",
        text: "磁盘剩余空间偏低（剩余 " + fmtBytes(status.disk_free) + "，低于两倍安全边际 " + fmtBytes((status.safety_margin ?? 0) * 2) + "），请尽快清理或扩容。",
      });
    }
    if (status.alert === "over") {
      alerts.push({ tone: "danger", text: "已超过存储上限：新的上传会被拒绝，请先清理或调高上限。" });
    } else if (status.alert === "warn") {
      alerts.push({ tone: "pending", text: "用量已超过上限的 90%，请留意空间余量。" });
    }
    if (status.trash_same_volume === false) {
      alerts.push({ tone: "danger", text: "回收区与数据区不在同一磁盘卷，删除与恢复可能异常，请联系系统管理员。" });
    }
  }

  const previewReady = Boolean(preview && previewKey === selectedKey);

  return (
    <>
      <section class="card sp-main">
        <header class="sp-head">
          <div class="sp-head-info">
            <UsageMeter status={status} isAdmin={cfg.isAdmin} authExpired={authExpired} onSaveLimit={saveLimit} />
          </div>
          {cfg.isAdmin && status && (
            <div class="sp-head-acts">
              <button type="button" class="btn btn-sm" id="btn-calibrate" disabled={calibrating} onClick={() => void recalibrate()}>
                <Icon name="restore" class="i-sm" />{calibrating ? "校准中…" : "重新校准用量"}
              </button>
            </div>
          )}
        </header>

        {authExpired && status && (
          <div class="sp-auth-bar" role="alert">
            <span class="sp-auth-msg"><Icon name="alert" class="i-sm" />登录已过期，重新登录后可继续操作</span>
            <a class="btn btn-sm btn-primary" href={loginHref()}>重新登录</a>
          </div>
        )}

        {status && (
          <div class="sp-metrics">
            <div class="sp-metric">
              <span class="sp-metric-lbl">已用空间</span>
              <span class="sp-metric-val">{fmtBytes(status.used)}</span>
            </div>
            <div class="sp-metric">
              <span class="sp-metric-lbl">上传预留</span>
              <span class="sp-metric-val">{fmtBytes(status.reserved)}</span>
            </div>
            <div class="sp-metric">
              <span class="sp-metric-lbl">回收区占用</span>
              <span class="sp-metric-val">{fmtBytes(status.trash_size)}</span>
            </div>
            <div class="sp-metric">
              <span class="sp-metric-lbl">磁盘剩余</span>
              <span class="sp-metric-val">{status.disk_unknown ? "暂不可用" : fmtBytes(status.disk_free)}</span>
            </div>
          </div>
        )}

        {alerts.length > 0 && (
          <div class="sp-alerts" id="space-alerts">
            {alerts.map((a, i) => (
              <div class="banner" data-tone={a.tone} key={i}><Icon name="alert" class="i-sm" /><p>{a.text}</p></div>
            ))}
          </div>
        )}

        {loadErr ? (
          <div class="sp-blank">
            <span class="sp-blank-art" data-tone="danger"><Icon name="alert" /></span>
            <h3>{authExpired ? "登录已过期" : "空间状态加载失败"}</h3>
            <p>{authExpired ? "当前会话已失效，重新登录后将返回本页。" : loadErr}</p>
            {authExpired ? (
              <a class="btn btn-sm btn-primary" href={loginHref()}>重新登录</a>
            ) : (
              <button type="button" class="btn btn-sm" onClick={() => void load()}>重试</button>
            )}
          </div>
        ) : !status ? (
          <div class="sp-skeleton" aria-hidden="true"><i /><i /><i /></div>
        ) : (
          <>
            <div class="sp-sec-head">
              <div class="sp-sec-title-wrap">
                <span class="sp-sec-title">批次</span>
                <span class="sp-count">{batches.length ? batches.length : "空"}</span>
                <span class="sp-sec-sub">
                  {cfg.isAdmin
                    ? "勾选可批量清理，或按类型层单独删除；已封版整层删除会自动归档封版记录"
                    : "版本管理员只读视图，清理与恢复需由系统管理员操作"}
                </span>
              </div>
              {batches.length > 0 && (
                <label class="field sp-filter-field">
                  <Icon name="search" class="i-sm" />
                  <input
                    type="search"
                    id="sp-filter"
                    aria-label="筛选项目或批次"
                    placeholder="筛选项目或批次"
                    value={filterQ}
                    onInput={(e) => setFilterQ(e.currentTarget.value)}
                    onKeyDown={(e) => { if (e.key === "Escape") setFilterQ(""); }}
                  />
                </label>
              )}
            </div>

            <OutcomeBox
              outcome={outcome}
              authExpired={authExpired}
              nameOf={nameOf}
              onClose={() => setOutcome({ kind: "none" })}
              onDropBlocked={(blocked, rest) => {
                const map: Record<string, Blocker[]> = {};
                blocked.forEach((b) => { map[b.path] = [{ code: "delete_blocked", text: b.reason }]; });
                setBlockedOf((prev) => ({ ...prev, ...map }));
                const nextSel: Record<string, boolean> = {};
                rest.forEach((r) => { nextSel[r] = true; });
                setSelected(nextSel);
                setOutcome({ kind: "none" });
                void runDeleteFlow(rest);
              }}
            />

            <div id="batch-list" class="sp-batch-list">
              {!batches.length ? (
                <div class="sp-blank sp-blank-compact">
                  <span class="sp-blank-art" data-tone="idle"><Icon name="folder" /></span>
                  <h3>还没有批次</h3>
                  <p>上传版本文件夹后，用量会按项目与批次汇总在这里。</p>
                </div>
              ) : !visibleBatches.length ? (
                <div class="sp-blank sp-blank-compact">
                  <h3>没有匹配的批次</h3>
                  <p>换个关键词试试，或清除当前筛选条件。</p>
                  <button type="button" class="btn btn-sm" onClick={() => setFilterQ("")}>清除筛选</button>
                </div>
              ) : (
                visibleBatches.map((b, idx) => {
                  const blockers = blockedOf[b.rel] ?? [];
                  const blocked = blockers.length > 0;
                  const picked = Boolean(selected[b.rel]) && !blocked;
                  const blkId = "blk-" + idx;
                  const updatedTxt = vrc().fmtTimeCard?.(b.updated) || "";
                  return (
                    <article
                      class={"sp-batch" + (blocked ? " is-blocked" : "") + (picked ? " is-picked" : "")}
                      data-batch={b.rel}
                      key={b.rel}
                    >
                      <header class="sp-batch-head">
                        {cfg.isAdmin && (
                          <label class="check" title={blocked ? "不能勾选：见下方原因" : undefined}>
                            <input
                              type="checkbox"
                              class="bsel"
                              value={b.rel}
                              checked={picked}
                              disabled={blocked}
                              aria-describedby={blocked ? blkId : undefined}
                              aria-label={"选择批次 " + b.project + " / " + b.batch}
                              onChange={(e) => {
                                const on = e.currentTarget.checked;
                                setSelected((prev) => {
                                  const next = { ...prev };
                                  if (on) next[b.rel] = true; else delete next[b.rel];
                                  return next;
                                });
                              }}
                            />
                            <svg class="ck" viewBox="0 0 22 22" aria-hidden="true">
                              <rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6" />
                              <path class="ck-mark" d="M6 11.5l3.5 3.5L16 8" />
                            </svg>
                          </label>
                        )}
                        <span class="sp-ficon" data-tone="folder"><Icon name="folder" /></span>
                        <div class="sp-batch-title-wrap">
                          <div class="sp-batch-title">
                            <h3>{b.batch}</h3>
                            <span class="sp-proj-badge">{b.project}</span>
                          </div>
                          <div class="sp-batch-meta">
                            <span>{fmtBytes(b.size)}</span>
                            {updatedTxt && <span>更新于 {updatedTxt}</span>}
                          </div>
                        </div>
                        {cfg.isAdmin && !blocked && (
                          <button
                            type="button"
                            class="btn btn-sm btn-del btn-icon sp-row-del"
                            data-del-batch={b.rel}
                            title="删除整个批次"
                            aria-label={"删除批次 " + b.project + " / " + b.batch}
                            onClick={() => void runDeleteFlow([b.rel])}
                          >
                            <Icon name="trash" class="i-sm" />
                          </button>
                        )}
                      </header>

                      {blocked && (
                        <div class="blockers" id={blkId}>
                          <p class="blk-title">{blockers.some((x) => x.code === "sealed") ? "已封版，不能删除：" : "现在不能删除这个批次："}</p>
                          <ul>
                            {blockers.map((blk, bi) => (
                              <li key={bi} data-code={blk.code || ""} data-tone={blk.code === "sealed" ? "sealed" : blk.code === "bad_request" ? "danger" : "pending"}>
                                <Icon name={blk.code === "sealed" ? "lock" : "alert"} class="i-sm" />
                                <span>{blk.text}</span>
                              </li>
                            ))}
                          </ul>
                        </div>
                      )}

                      <div class="sp-layers">
                        {sortLayers(b.layers).map((l) => {
                          const st = l.seal_state || "unsealed";
                          return (
                            <div class="sp-layer-row" data-tone={l.name === "正式版本" ? "formal" : "feature"} key={l.rel}>
                              <span class="sp-layer-bar" aria-hidden="true" />
                              <div class="sp-layer-info">
                                <span class="sp-layer-name">{l.name}</span>
                                <span class="cap" data-tone={SEAL_TONE[st] || "idle"}>{SEAL_TEXT[st] || st}</span>
                                {l.jfrog_summary && <span class="sp-layer-jf">JFrog：{l.jfrog_summary}</span>}
                              </div>
                              {cfg.isAdmin && (
                                <button
                                  type="button"
                                  class="btn btn-sm btn-del sp-row-del"
                                  data-del-layer={l.rel}
                                  onClick={() => void deleteLayer(l)}
                                >
                                  删除本层
                                </button>
                              )}
                            </div>
                          );
                        })}
                      </div>
                    </article>
                  );
                })
              )}
            </div>
          </>
        )}
      </section>

      {cfg.isAdmin && selectedList.length > 0 && (
        <div class="actionbar glass glass-strong" id="cleanup-bar" role="region" aria-label="批量清理">
          <div class="grow cleanup-sum" id="cleanup-sum" aria-live="polite">
            {!previewReady || !preview ? (
              <>
                <b>已选 {selectedList.length} 个批次</b>
                <span class="muted">{previewErr || "正在计算可释放的空间…"}</span>
              </>
            ) : (
              <>
                <b>
                  已选 {selectedList.length} 个批次，可释放{" "}
                  <span class="num" data-field="total_bytes" data-bytes={preview.total_bytes}>{fmtGB(preview.total_bytes)} GB</span>
                </b>
                <span class="readout">
                  当前已用 <span class="num" data-field="used_bytes" data-bytes={preview.used_bytes}>{fmtGB(preview.used_bytes)} GB</span>
                  {" → "}删除后已用 <span class="num" data-field="used_after_bytes" data-bytes={preview.used_after_bytes}>{fmtGB(preview.used_after_bytes)} GB</span>
                  {"（"}
                  {preview.quota_set ? (
                    <>上限 <span class="num" data-field="quota_bytes" data-bytes={preview.quota_bytes}>{fmtGB(preview.quota_bytes)} GB</span></>
                  ) : (
                    <span data-field="quota_bytes" data-bytes="">未设上限</span>
                  )}
                  {"）"}
                </span>
              </>
            )}
          </div>
          <button type="button" class="btn btn-sm btn-ghost" id="btn-cleanup-clear" onClick={() => setSelected({})}>取消选择</button>
          <button
            type="button"
            class="btn btn-sm"
            id="btn-cleanup-go"
            aria-disabled={!previewReady || flowBusy ? "true" : undefined}
            title={!previewReady ? (previewErr ? "删除预览失败，稍后再试" : "正在计算可释放的空间…") : undefined}
            onClick={() => { if (previewReady && !flowBusyRef.current) void runDeleteFlow(selectedList); }}
          >
            删除所选…
          </button>
        </div>
      )}

      <TrashSection
        items={trash}
        retentionDays={status?.trash_retention_days || 7}
        isAdmin={cfg.isAdmin}
        onRestore={restoreItem}
        onRelease={releaseItem}
        onEmpty={emptyTrash}
      />

      <ArchiveSection
        archives={status?.archives ?? []}
        isAdmin={cfg.isAdmin}
        onRestore={restoreItem}
      />
    </>
  );
}

const mount = document.getElementById("space-app");
if (mount) {
  const cfg: SpaceConfig = {
    isAdmin: mount.dataset["admin"] === "1",
    csrf: mount.dataset["csrf"] ?? "",
  };
  mount.textContent = "";
  render(<SpaceApp cfg={cfg} />, mount);
}
