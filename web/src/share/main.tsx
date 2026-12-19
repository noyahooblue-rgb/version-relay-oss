// Redesign v2 batch 6: the share area on the new front-end stack
// (TypeScript + Preact, bundled by esbuild into web/static/dist). Same
// endpoints, texts and styles as the rc6 share.js it replaces; the
// state lives in one component instead of the DOM.

import { render } from "preact";
import { useCallback, useEffect, useRef, useState } from "preact/hooks";
import { errorCode, errorMessage, getJSON, postForm, postJSON } from "../lib/api";
import { encRel, fmtBytes } from "../lib/format";
import { confirmAsk, toast } from "../lib/vr";
import type { PageConfig, ShareItem, ShareList, TrashList } from "./types";

type Msg = { text: string; err: boolean };

function Quota(props: { used: number; quota: number; loaded: boolean; isAdmin: boolean; onSave: (gb: number) => void }) {
  const [gb, setGb] = useState("");
  const pct = props.quota > 0 ? Math.min(100, Math.round((props.used / props.quota) * 100)) : 0;
  return (
    <section class="card section share-card">
      <div class="share-quota-head">
        <div>
          <div class="eyebrow">独立配额</div>
          <div id="share-quota-text" class="t14 share-quota-text">
            {props.loaded ? "已用 " + fmtBytes(props.used) + " / 配额 " + fmtBytes(props.quota) + "（" + pct + "%）" : "加载中…"}
          </div>
        </div>
        {props.isAdmin && (
          <div id="share-admin-quota" class="share-admin-quota">
            <input type="number" id="inp-share-quota" class="input share-quota-input" min="0.1" step="0.5" placeholder="GB"
              value={gb} onInput={(e) => setGb(e.currentTarget.value)} />
            <button type="button" class="btn btn-sm" id="btn-save-quota" onClick={() => props.onSave(parseFloat(gb))}>调整配额 (GB)</button>
          </div>
        )}
      </div>
      <div class="share-quota-track">
        <div id="share-quota-bar" class="share-quota-fill" style={{ width: pct + "%" }} />
      </div>
    </section>
  );
}

function FileTable(props: { items: ShareItem[]; canManage: boolean; onDelete: (it: ShareItem) => void }) {
  return (
    <table class="table share-table">
      <thead>
        <tr><th>名称</th><th class="num">大小</th><th>修改时间</th><th class="num">操作</th></tr>
      </thead>
      <tbody>
        {props.items.map((it) => {
          const href = (it.is_dir ? "/share/" : "/share-raw/") + encRel(it.rel);
          return (
            <tr class="share-row" key={it.rel}>
              <td>{it.is_dir ? <a href={href} class="share-dir">{it.name}/</a> : <a href={href}>{it.name}</a>}</td>
              <td class="mono num">{it.is_dir ? "—" : it.size_str}</td>
              <td class="muted">{it.mod_time}</td>
              <td class="num">
                <a class="btn btn-sm" href={href}>{it.is_dir ? "打开" : "下载"}</a>
                {props.canManage && (
                  <>
                    {" "}
                    <button type="button" class="btn btn-sm btn-danger share-del-btn" onClick={() => props.onDelete(it)}>删除</button>
                  </>
                )}
              </td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

function TrashCard(props: { trash: TrashList | null; error: string; onRestore: (session: string) => Promise<void> }) {
  const [busy, setBusy] = useState<Record<string, boolean>>({});
  const items = props.trash?.items ?? [];
  const restore = async (session: string) => {
    setBusy((b) => ({ ...b, [session]: true }));
    try {
      await props.onRestore(session);
    } finally {
      setBusy((b) => ({ ...b, [session]: false }));
    }
  };
  return (
    <section class="card section share-card" id="share-trash-card">
      <div class="eyebrow">共享区回收区</div>
      <p class="muted" id="share-trash-hint">
        {props.trash ? "删除和被替换的文件在这里保留 " + (props.trash.retention_days || 0) + " 天，到期自动清除。" : ""}
      </p>
      <div id="share-trash-body">
        {props.error ? <p class="msg err">{props.error}</p>
          : !props.trash ? "加载中…"
          : !items.length ? <p class="muted">回收区是空的</p>
          : (
            <table class="table share-table">
              <thead><tr><th>原位置</th><th>原因</th><th>操作人</th><th>到期</th><th class="num">操作</th></tr></thead>
              <tbody>
                {items.map((it) => (
                  <tr class="share-row" key={it.session}>
                    <td>{it.rel + (it.is_dir ? "/" : "")}</td>
                    <td>{it.kind === "replace" ? "被替换" : "删除"}</td>
                    <td>{it.operator}</td>
                    <td class="muted">{it.expires_at}</td>
                    <td class="num">
                      <button type="button" class="btn btn-sm share-restore-btn" disabled={!!busy[it.session]} onClick={() => restore(it.session)}>恢复</button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
      </div>
    </section>
  );
}

function ShareApp({ cfg }: { cfg: PageConfig }) {
  const [list, setList] = useState<ShareList | null>(null);
  const [listErr, setListErr] = useState("");
  const [trash, setTrash] = useState<TrashList | null>(null);
  const [trashErr, setTrashErr] = useState("");
  const [msg, setMsg] = useState<Msg>({ text: "", err: false });
  const [uploading, setUploading] = useState(false);
  const [dirName, setDirName] = useState("");
  const fileRef = useRef<HTMLInputElement>(null);
  // Undo toasts still on screen, by trash session: a manual restore
  // from the trash card closes the matching one.
  const undoToasts = useRef<Record<string, () => void>>({});

  const ok = (text: string) => setMsg({ text, err: false });
  const fail = (text: string) => setMsg({ text, err: true });

  const loadList = useCallback(async () => {
    try {
      const d = await getJSON<ShareList>("/api/share/list?path=" + encodeURIComponent(cfg.path));
      setList(d);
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

  useEffect(() => {
    void loadList();
    void loadTrash();
  }, [loadList, loadTrash]);

  const items = list?.items ?? [];

  const restore = async (session: string, label?: string) => {
    try {
      const d = await postJSON<{ rel: string }>("/api/share/trash/restore", cfg.csrf, { session });
      undoToasts.current[session]?.();
      delete undoToasts.current[session];
      ok("已恢复 " + (label ?? d.rel));
      void loadList();
      void loadTrash();
    } catch (e) {
      fail(errorMessage(e));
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
      ok("");
      void loadList();
      void loadTrash();
      const sess = d.trash_session;
      undoToasts.current[sess] = toast("已删除「" + it.name + "」", {
        ms: 10000,
        undo: () => {
          delete undoToasts.current[sess];
          void restore(sess, it.rel);
        },
      });
    } catch (e) {
      fail(errorMessage(e));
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

  const upload = async () => {
    const file = fileRef.current?.files?.[0];
    if (!file) return fail("请先选择要上传的文件");
    // A same-name file is never replaced silently; a same-name folder
    // cannot be replaced by a file.
    if (items.some((x) => x.is_dir && x.name === file.name)) {
      return fail("当前目录已有同名文件夹「" + file.name + "」，请先改文件名再上传");
    }
    let overwrite = false;
    if (items.some((x) => !x.is_dir && x.name === file.name)) {
      if (!(await askReplace(file.name))) return ok("已取消，未替换");
      overwrite = true;
    }
    setUploading(true);
    try {
      for (;;) {
        const fd = new FormData();
        fd.append("path", cfg.path);
        if (overwrite) fd.append("overwrite", "1");
        fd.append("file", file);
        try {
          const d = await postForm<{ rel: string }>("/api/share/upload", cfg.csrf, fd);
          if (fileRef.current) fileRef.current.value = "";
          ok((overwrite ? "已替换 " : "已上传 ") + d.rel);
          void loadList();
          if (overwrite) void loadTrash();
          return;
        } catch (e) {
          // Someone else uploaded the same name meanwhile.
          if (errorCode(e) === "exists" && !overwrite) {
            if (!(await askReplace(file.name))) return ok("已取消，未替换");
            overwrite = true;
            continue;
          }
          return fail(errorMessage(e));
        }
      }
    } finally {
      setUploading(false);
    }
  };

  const mkdir = async () => {
    const name = dirName.trim();
    if (!name) return fail("请输入目录名");
    const rel = cfg.path ? cfg.path + "/" + name : name;
    try {
      await postJSON("/api/share/mkdir", cfg.csrf, { path: rel });
      setDirName("");
      ok("已新建目录 " + rel);
      void loadList();
    } catch (e) {
      fail(errorMessage(e));
    }
  };

  const saveQuota = async (gb: number) => {
    if (!gb || gb <= 0) return fail("请输入大于 0 的配额（GB）");
    try {
      await postJSON("/api/share/quota", cfg.csrf, { quota_gb: gb });
      ok("共享区配额已更新为 " + gb + " GB");
      void loadList();
    } catch (e) {
      fail(errorMessage(e));
    }
  };

  return (
    <>
      <Quota used={list?.used_bytes ?? 0} quota={list?.quota_bytes ?? 0} loaded={!!list} isAdmin={cfg.isAdmin} onSave={saveQuota} />
      {cfg.canManage && (
        <section class="card section share-card" id="share-manage-bar">
          <div class="share-manage-row">
            <input type="file" id="inp-share-file" class="input share-file-input" ref={fileRef} />
            <button type="button" class="btn btn-primary" id="btn-share-upload" disabled={uploading} onClick={upload}>上传文件</button>
            <input type="text" id="inp-share-mkdir" class="input share-mkdir-input" placeholder="新建目录名"
              value={dirName} onInput={(e) => setDirName(e.currentTarget.value)} />
            <button type="button" class="btn" id="btn-share-mkdir" onClick={mkdir}>新建目录</button>
          </div>
          <p class={"msg share-msg " + (msg.err ? "err" : "info")} id="share-msg" aria-live="polite">{msg.text}</p>
        </section>
      )}
      <section class="card section share-list-card">
        <div id="share-list-body" class="share-list-body">
          {listErr ? (
            <div class="empty"><h3>加载失败</h3><p>{listErr}</p></div>
          ) : !list ? "加载中…" : !items.length ? (
            <div class="empty"><h3>当前目录为空</h3><p>未登录可直接浏览和下载共享区文件；管理员可上传文件。</p></div>
          ) : (
            <FileTable items={items} canManage={cfg.canManage} onDelete={del} />
          )}
        </div>
      </section>
      {cfg.canManage && <TrashCard trash={trash} error={trashErr} onRestore={(s) => restore(s)} />}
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
