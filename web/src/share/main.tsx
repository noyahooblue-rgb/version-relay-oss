// Redesign v2 visual pass: the share area.
//
// One working surface instead of four stacked cards (Linear: "reduce
// visual noise"): a header with the quota meter and the page's only
// primary action (Primer: one primary per view), the file table with
// type icons, right-aligned tabular sizes and quiet row actions that
// turn red only on the delete icon (Primer: danger used sparingly;
// Carbon: trash icon for delete), drag-and-drop anywhere on the list
// with a per-file progress queue (eBay Playbook file uploading), a
// Blankslate-style empty state, and the trash as a collapsible section.
// Form controls are the shared .field component with units inside the
// field (Geist Input suffix). Behaviour and endpoints are unchanged:
// same-name files are never replaced silently, deletes go to the trash
// with a 10-second undo.

import { render } from "preact";
import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { errorCode, errorMessage, getJSON, postJSON, uploadWithProgress } from "../lib/api";
import { encRel, fmtBytes } from "../lib/format";
import { Icon } from "../lib/icons";
import { confirmAsk, toast } from "../lib/vr";
import type { PageConfig, ShareItem, ShareList, TrashList } from "./types";

type Job = { id: number; name: string; size: number; progress: number; state: "wait" | "run" | "done" | "fail" | "skip"; note: string };

function fileTone(name: string): string {
  const ext = name.toLowerCase().split(".").pop() ?? "";
  if (["zip", "jar", "war", "7z", "rar", "gz", "tgz", "tar"].includes(ext)) return "zip";
  if (["pdf"].includes(ext)) return "pdf";
  if (["xls", "xlsx", "csv"].includes(ext)) return "xls";
  if (["doc", "docx", "md", "txt", "rtf"].includes(ext)) return "doc";
  return "other";
}

function Meter(props: { used: number; quota: number; loaded: boolean; isAdmin: boolean; onSave: (gb: number) => Promise<boolean> }) {
  const [editing, setEditing] = useState(false);
  const [gb, setGb] = useState("");
  const pct = props.quota > 0 ? Math.min(100, (props.used / props.quota) * 100) : 0;
  const tone = pct >= 90 ? "danger" : pct >= 75 ? "pending" : "primary";
  const save = async () => {
    if (await props.onSave(parseFloat(gb))) { setEditing(false); setGb(""); }
  };
  if (editing) {
    return (
      <div class="sh-meter sh-meter-edit" id="share-admin-quota">
        <label class="field sh-quota-field">
          <input type="number" id="inp-share-quota" class="sans" min="0.1" step="any" autoFocus
            aria-label="共享区配额" placeholder={(props.quota / 1073741824).toFixed(0)} value={gb}
            onInput={(e) => setGb(e.currentTarget.value)}
            onKeyDown={(e) => { if (e.key === "Enter") void save(); if (e.key === "Escape") setEditing(false); }} />
          <span class="suffix">GB</span>
        </label>
        <button type="button" class="btn btn-sm btn-primary" id="btn-save-quota" onClick={save}>保存</button>
        <button type="button" class="btn btn-sm btn-ghost" onClick={() => setEditing(false)}>取消</button>
      </div>
    );
  }
  return (
    <div class="sh-meter" data-tone={tone}>
      <div class="sh-meter-text" id="share-quota-text">
        {props.loaded ? <><b>{fmtBytes(props.used)}</b><span class="muted"> / {fmtBytes(props.quota)}</span></> : <span class="muted">加载中…</span>}
      </div>
      <div class="sh-meter-track" role="meter" aria-label="共享区已用空间" aria-valuemin={0} aria-valuemax={100} aria-valuenow={Math.round(pct)}>
        <div id="share-quota-bar" class="sh-meter-fill" style={{ width: Math.max(pct, props.used > 0 ? 1.5 : 0) + "%" }} />
      </div>
      {props.isAdmin && (
        <button type="button" class="btn btn-sm btn-ghost sh-meter-edit-btn" id="btn-edit-quota" onClick={() => setEditing(true)}>调整</button>
      )}
    </div>
  );
}

function Queue(props: { jobs: Job[]; onClear: () => void }) {
  if (!props.jobs.length) return null;
  const running = props.jobs.some((j) => j.state === "wait" || j.state === "run");
  const done = props.jobs.filter((j) => j.state === "done").length;
  return (
    <div class="sh-queue" aria-live="polite">
      <div class="sh-queue-head">
        <span class="t13">{running ? "正在上传 " + (done + 1) + " / " + props.jobs.length : "上传完成 " + done + " / " + props.jobs.length}</span>
        {!running && <button type="button" class="btn btn-sm btn-ghost" onClick={props.onClear}>收起</button>}
      </div>
      {props.jobs.map((j) => (
        <div class="sh-job" data-state={j.state} key={j.id}>
          <span class="sh-job-icon">
            {j.state === "done" ? <Icon name="check" class="i-sm" /> : j.state === "fail" || j.state === "skip" ? <Icon name="alert" class="i-sm" /> : <Icon name="upload" class="i-sm" />}
          </span>
          <span class="sh-job-name" title={j.name}>{j.name}</span>
          <span class="sh-job-note">{j.note || (j.state === "run" ? Math.round(j.progress * 100) + "%" : j.state === "wait" ? "等待中" : fmtBytes(j.size))}</span>
          {j.state === "run" && <span class="sh-job-bar"><span style={{ width: j.progress * 100 + "%" }} /></span>}
        </div>
      ))}
    </div>
  );
}

function FileTable(props: {
  items: ShareItem[];
  canManage: boolean;
  newDir: boolean;
  onCreateDir: (name: string) => Promise<boolean>;
  onCancelDir: () => void;
  onDelete: (it: ShareItem) => void;
}) {
  const [dirName, setDirName] = useState("");
  const create = async () => { if (await props.onCreateDir(dirName)) setDirName(""); };
  return (
    <table class="sh-table">
      <thead>
        <tr>
          <th>名称</th>
          <th class="num sh-col-size">大小</th>
          <th class="sh-col-time">修改时间</th>
          <th class="sh-col-act"><span class="sr-only">操作</span></th>
        </tr>
      </thead>
      <tbody>
        {props.newDir && (
          <tr class="sh-row sh-row-new">
            <td colSpan={4}>
              <div class="sh-newdir">
                <span class="sh-ficon" data-tone="folder"><Icon name="folder" /></span>
                <label class="field sh-newdir-field">
                  <input type="text" id="inp-share-mkdir" class="sans" placeholder="文件夹名称" autoFocus value={dirName}
                    onInput={(e) => setDirName(e.currentTarget.value)}
                    onKeyDown={(e) => { if (e.key === "Enter") void create(); if (e.key === "Escape") props.onCancelDir(); }} />
                </label>
                <button type="button" class="btn btn-sm btn-primary" id="btn-share-mkdir" onClick={create}>创建</button>
                <button type="button" class="btn btn-sm btn-ghost" onClick={props.onCancelDir}>取消</button>
              </div>
            </td>
          </tr>
        )}
        {props.items.map((it) => {
          const href = (it.is_dir ? "/share/" : "/share-raw/") + encRel(it.rel);
          return (
            <tr class="sh-row" key={it.rel}>
              <td class="sh-name">
                <a href={href} class="sh-link" {...(it.is_dir ? {} : { download: it.name })}>
                  <span class="sh-ficon" data-tone={it.is_dir ? "folder" : fileTone(it.name)}><Icon name={it.is_dir ? "folder" : "file"} /></span>
                  <span class="sh-ftext">
                    <span class="sh-fname">{it.name}</span>
                    <span class="sh-sub">{!it.is_dir && <span class="sh-sub-size">{it.size_str}</span>}<span>{it.mod_time}</span></span>
                  </span>
                </a>
              </td>
              <td class="num mono-num sh-col-size">{it.is_dir ? "" : it.size_str}</td>
              <td class="sh-col-time muted mono-num">{it.mod_time}</td>
              <td class="sh-col-act">
                <div class="sh-acts">
                  {it.is_dir ? (
                    <a class="btn btn-sm btn-ghost btn-icon" href={href} title="打开" aria-label={"打开 " + it.name}><Icon name="chevron" class="i-sm" /></a>
                  ) : (
                    <a class="btn btn-sm btn-ghost btn-icon" href={href} download={it.name} title="下载" aria-label={"下载 " + it.name}><Icon name="download" class="i-sm" /></a>
                  )}
                  {props.canManage && (
                    <button type="button" class="btn btn-sm btn-del btn-icon share-del-btn" title="删除" aria-label={"删除 " + it.name}
                      onClick={() => props.onDelete(it)}><Icon name="trash" class="i-sm" /></button>
                  )}
                </div>
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

function TrashSection(props: { trash: TrashList | null; error: string; onRestore: (session: string) => Promise<void> }) {
  const items = props.trash?.items ?? [];
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  const restore = async (session: string) => {
    setBusy((b) => ({ ...b, [session]: true }));
    try { await props.onRestore(session); } finally { setBusy((b) => ({ ...b, [session]: false })); }
  };
  return (
    <section class="card section sh-trash" id="share-trash-card" data-open={open ? "1" : "0"}>
      <button type="button" class="sh-trash-head" aria-expanded={open} onClick={() => setOpen(!open)}>
        <Icon name="chevron" class="i-sm sh-chev" />
        <span class="sh-trash-title">回收区</span>
        <span class="sh-count">{props.trash ? items.length : "…"}</span>
        <span class="muted t13 sh-trash-hint" id="share-trash-hint">
          {props.trash ? "删除和被替换的文件保留 " + (props.trash.retention_days || 0) + " 天，到期自动清除" : ""}
        </span>
      </button>
      {open && (
        <div id="share-trash-body" class="sh-trash-body">
          {props.error ? <p class="sh-inline-err">{props.error}</p>
            : !props.trash ? <p class="muted t13 sh-pad">加载中…</p>
            : !items.length ? <p class="muted t13 sh-pad">回收区是空的</p>
            : (
              <table class="sh-table">
                <thead><tr><th>原位置</th><th>原因</th><th class="sh-col-time">操作人</th><th class="sh-col-time">到期</th><th class="sh-col-act"><span class="sr-only">操作</span></th></tr></thead>
                <tbody>
                  {items.map((it) => (
                    <tr class="sh-row" key={it.session}>
                      <td class="sh-name">
                        <span class="sh-link sh-link-static">
                          <span class="sh-ficon" data-tone={it.is_dir ? "folder" : fileTone(it.rel)}><Icon name={it.is_dir ? "folder" : "file"} /></span>
                          <span class="sh-fname">{it.rel}</span>
                        </span>
                      </td>
                      <td><span class="sh-badge" data-tone={it.kind === "replace" ? "pending" : "idle"}>{it.kind === "replace" ? "被替换" : "已删除"}</span></td>
                      <td class="sh-col-time">{it.operator}</td>
                      <td class="sh-col-time muted mono-num">{it.expires_at}</td>
                      <td class="sh-col-act">
                        <button type="button" class="btn btn-sm btn-tinted share-restore-btn" disabled={!!busy[it.session]} onClick={() => restore(it.session)}>
                          <Icon name="restore" class="i-sm" />恢复
                        </button>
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

function ShareApp({ cfg }: { cfg: PageConfig }) {
  const [list, setList] = useState<ShareList | null>(null);
  const [listErr, setListErr] = useState("");
  const [trash, setTrash] = useState<TrashList | null>(null);
  const [trashErr, setTrashErr] = useState("");
  const [jobs, setJobs] = useState<Job[]>([]);
  const [newDir, setNewDir] = useState(false);
  const [dragging, setDragging] = useState(false);
  const fileRef = useRef<HTMLInputElement>(null);
  const dragDepth = useRef(0);
  const jobSeq = useRef(0);
  const undoToasts = useRef<Record<string, () => void>>({});
  const busy = jobs.some((j) => j.state === "wait" || j.state === "run");

  const loadList = useCallback(async () => {
    try {
      setList(await getJSON<ShareList>("/api/share/list?path=" + encodeURIComponent(cfg.path)));
      setListErr("");
    } catch (e) {
      setListErr(errorMessage(e));
    }
  }, [cfg.path]);

  const loadTrash = useCallback(async () => {
    if (!cfg.canManage) return;
    try {
      setTrash(await postJSON<TrashList>("/api/share/trash/list", cfg.csrf));
      setTrashErr("");
    } catch (e) {
      setTrashErr(errorMessage(e));
    }
  }, [cfg.canManage, cfg.csrf]);

  useEffect(() => { void loadList(); void loadTrash(); }, [loadList, loadTrash]);

  const items = list?.items ?? [];

  const restore = async (session: string, label?: string) => {
    try {
      const d = await postJSON<{ rel: string }>("/api/share/trash/restore", cfg.csrf, { session });
      undoToasts.current[session]?.();
      delete undoToasts.current[session];
      toast("已恢复「" + (label ?? d.rel) + "」");
      void loadList();
      void loadTrash();
    } catch (e) {
      toast(errorMessage(e), { error: true });
    }
  };

  const del = async (it: ShareItem) => {
    const yes = await confirmAsk({
      level: it.is_dir ? 2 : 1,
      title: "删除" + (it.is_dir ? "文件夹" : "文件") + "「" + it.name + "」？",
      lead: it.is_dir ? "文件夹里的全部内容会一起移入共享区回收区。" : "文件会移入共享区回收区。",
      cons: ["在回收区保留一段时间，期间可以恢复", "下载链接会立即失效"],
      confirmText: "删除",
      danger: true,
    });
    if (!yes) return;
    try {
      const d = await postJSON<{ trash_session: string }>("/api/share/delete", cfg.csrf, { path: it.rel });
      void loadList();
      void loadTrash();
      const sess = d.trash_session;
      undoToasts.current[sess] = toast("已删除「" + it.name + "」", {
        ms: 10000,
        undo: () => { delete undoToasts.current[sess]; void restore(sess, it.rel); },
      });
    } catch (e) {
      toast(errorMessage(e), { error: true });
    }
  };

  const askReplace = (name: string) =>
    confirmAsk({
      level: 2,
      title: "替换「" + name + "」？",
      lead: "当前目录已有同名文件。",
      cons: ["旧文件会先移入共享区回收区，可以恢复"],
      confirmText: "替换",
      danger: true,
    });

  const patch = (id: number, p: Partial<Job>) => setJobs((js) => js.map((j) => (j.id === id ? { ...j, ...p } : j)));

  // Files go one at a time: each may need its own replace decision, and
  // the quota check on the server sees the previous file first.
  const uploadFiles = async (files: File[]) => {
    if (!files.length || busy) return;
    const batch: Job[] = files.map((f) => ({ id: ++jobSeq.current, name: f.name, size: f.size, progress: 0, state: "wait", note: "" }));
    setJobs(batch);
    let replaced = false;
    for (let i = 0; i < files.length; i++) {
      const file = files[i]!;
      const id = batch[i]!.id;
      if (items.some((x) => x.is_dir && x.name === file.name)) {
        patch(id, { state: "skip", note: "已有同名文件夹，未上传" });
        continue;
      }
      let overwrite = false;
      if (items.some((x) => !x.is_dir && x.name === file.name)) {
        if (!(await askReplace(file.name))) { patch(id, { state: "skip", note: "已取消，未替换" }); continue; }
        overwrite = true;
      }
      patch(id, { state: "run" });
      for (;;) {
        const fd = new FormData();
        fd.append("path", cfg.path);
        if (overwrite) fd.append("overwrite", "1");
        fd.append("file", file);
        try {
          await uploadWithProgress<{ rel: string }>("/api/share/upload", cfg.csrf, fd, (p) => patch(id, { progress: p }));
          patch(id, { state: "done", progress: 1, note: overwrite ? "已替换" : "" });
          replaced = replaced || overwrite;
          break;
        } catch (e) {
          if (errorCode(e) === "exists" && !overwrite) {
            if (!(await askReplace(file.name))) { patch(id, { state: "skip", note: "已取消，未替换" }); break; }
            overwrite = true;
            continue;
          }
          patch(id, { state: "fail", note: errorMessage(e) });
          break;
        }
      }
      void loadList();
    }
    if (fileRef.current) fileRef.current.value = "";
    if (replaced) void loadTrash();
  };

  const createDir = async (raw: string): Promise<boolean> => {
    const name = raw.trim();
    if (!name) { toast("请输入文件夹名称", { error: true }); return false; }
    const rel = cfg.path ? cfg.path + "/" + name : name;
    try {
      await postJSON("/api/share/mkdir", cfg.csrf, { path: rel });
      setNewDir(false);
      toast("已新建文件夹「" + name + "」");
      void loadList();
      return true;
    } catch (e) {
      toast(errorMessage(e), { error: true });
      return false;
    }
  };

  const saveQuota = async (gb: number): Promise<boolean> => {
    if (!gb || gb <= 0) { toast("请输入大于 0 的配额", { error: true }); return false; }
    try {
      await postJSON("/api/share/quota", cfg.csrf, { quota_gb: gb });
      toast("共享区配额已调整为 " + gb + " GB");
      void loadList();
      return true;
    } catch (e) {
      toast(errorMessage(e), { error: true });
      return false;
    }
  };

  const hasFiles = (e: DragEvent) => !!e.dataTransfer && Array.from(e.dataTransfer.types).includes("Files");
  const dropProps = cfg.canManage ? {
    onDragEnter: (e: DragEvent) => { if (!hasFiles(e)) return; e.preventDefault(); dragDepth.current++; setDragging(true); },
    onDragOver: (e: DragEvent) => { if (hasFiles(e)) e.preventDefault(); },
    onDragLeave: () => { dragDepth.current = Math.max(0, dragDepth.current - 1); if (!dragDepth.current) setDragging(false); },
    onDrop: (e: DragEvent) => {
      e.preventDefault();
      dragDepth.current = 0;
      setDragging(false);
      void uploadFiles(Array.from(e.dataTransfer?.files ?? []));
    },
  } : {};

  const count = items.length;
  return (
    <>
      <section class="card sh-main" data-dragging={dragging ? "1" : "0"} {...dropProps}>
        <header class="sh-head">
          <div class="sh-head-info">
            <span class="sh-count-text">{!list ? "加载中…" : count ? count + " 个项目" : "空文件夹"}</span>
            <Meter used={list?.used_bytes ?? 0} quota={list?.quota_bytes ?? 0} loaded={!!list} isAdmin={cfg.isAdmin} onSave={saveQuota} />
          </div>
          {cfg.canManage && (
            <div class="sh-head-acts" id="share-manage-bar">
              <button type="button" class="btn btn-sm" id="btn-share-newdir" onClick={() => setNewDir(true)} disabled={newDir}>
                <Icon name="folder-plus" class="i-sm" />新建文件夹
              </button>
              <button type="button" class="btn btn-sm btn-primary" id="btn-share-upload" disabled={busy} onClick={() => fileRef.current?.click()}>
                <Icon name="upload" class="i-sm" />上传文件
              </button>
              <input type="file" id="inp-share-file" multiple hidden ref={fileRef}
                onChange={(e) => void uploadFiles(Array.from(e.currentTarget.files ?? []))} />
            </div>
          )}
        </header>
        <Queue jobs={jobs} onClear={() => setJobs([])} />
        <div id="share-list-body" class="sh-body">
          {listErr ? (
            <div class="sh-blank">
              <span class="sh-blank-art" data-tone="danger"><Icon name="alert" /></span>
              <h3>列表加载失败</h3>
              <p>{listErr}</p>
              <button type="button" class="btn btn-sm" onClick={() => void loadList()}>重试</button>
            </div>
          ) : !list ? (
            <div class="sh-skeleton" aria-hidden="true"><i /><i /><i /></div>
          ) : !count && !newDir ? (
            cfg.canManage ? (
              <button type="button" class="sh-blank sh-dropzone" onClick={() => fileRef.current?.click()}>
                <span class="sh-blank-art"><Icon name="upload" /></span>
                <h3>拖拽文件到这里上传</h3>
                <p>或 <span class="sh-fake-link">选择文件</span>，可一次选多个</p>
              </button>
            ) : (
              <div class="sh-blank">
                <span class="sh-blank-art"><Icon name="inbox" /></span>
                <h3>这个文件夹是空的</h3>
                <p>管理员上传的文件会出现在这里，无需登录即可下载。</p>
              </div>
            )
          ) : (
            <FileTable items={items} canManage={cfg.canManage} newDir={newDir}
              onCreateDir={createDir} onCancelDir={() => setNewDir(false)} onDelete={del} />
          )}
        </div>
        {dragging && (
          <div class="sh-drop-overlay" aria-hidden="true">
            <span class="sh-blank-art"><Icon name="upload" /></span>
            <b>松开即可上传到{cfg.path ? "「" + cfg.path.split("/").pop() + "」" : "共享区"}</b>
          </div>
        )}
      </section>
      {cfg.canManage && <TrashSection trash={trash} error={trashErr} onRestore={(s) => restore(s)} />}
    </>
  );
}

const mount = document.getElementById("share-app");
if (mount) {
  const cfg: PageConfig = {
    path: mount.dataset["path"] ?? "",
    canManage: mount.dataset["canManage"] === "1",
    isAdmin: mount.dataset["admin"] === "1",
    csrf: mount.dataset["csrf"] ?? "",
  };
  mount.textContent = "";
  render(<ShareApp cfg={cfg} />, mount);
}
