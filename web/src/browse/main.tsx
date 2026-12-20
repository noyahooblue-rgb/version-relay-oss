// Redesign v2 visual pass: browse page interactions on TypeScript.
// Replaces web/static/browse.js with typed API calls (liveCSRF + 401
// auth-expired recovery via isAuthError) and inline new-folder creation
// (.br-newdir + .field per docs/design-system.md) while keeping full
// compatibility with upload.js, seal.js, jfrog.js, pkgview.js and app.js.

import { ApiError, errorCode, errorMessage, isAuthError, postJSON } from "../lib/api";
import type {
  BatchBlockedItem,
  BlockerItem,
  BrowseConfig,
  DeletePrepareResp,
  DeletePreviewRow,
  JFrogLatestResp,
  LayerStatusResp,
  SpaceLayerStatus,
  SpaceStatusResp,
  VRCHelpers,
} from "./types";

const win = window as unknown as { VRC?: VRCHelpers; __VR__?: BrowseConfig };
const C = (win.VRC = win.VRC || ({} as VRCHelpers));
const cfg: BrowseConfig = win.__VR__ || {};
const pageCSRF = cfg.csrf || "";

const esc = (s: unknown): string => C.esc(s);
const cssEsc = (v: string): string =>
  typeof window.CSS !== "undefined" && typeof window.CSS.escape === "function"
    ? window.CSS.escape(v)
    : String(v).replace(/["\\]/g, "\\$&");

function notifyAuthExpired(): void {
  const next = encodeURIComponent(window.location.pathname || "/browse/");
  const go = () => { window.location.href = "/login?next=" + next; };
  C.toast("登录已过期，请重新登录", { error: true, ms: 8000 });
  const bar = document.getElementById("br-auth-bar");
  if (bar) {
    bar.hidden = false;
    const link = bar.querySelector<HTMLAnchorElement>("a[data-relogin]");
    if (link) link.href = "/login?next=" + next;
    return;
  }
  const host = document.querySelector(".br-main") || document.querySelector("main.container");
  if (!host) return;
  const el = document.createElement("div");
  el.id = "br-auth-bar";
  el.className = "br-auth-bar";
  el.setAttribute("role", "alert");
  el.innerHTML =
    '<span>登录已过期，重新登录后将返回当前目录</span>' +
    '<a class="btn btn-sm btn-primary" data-relogin href="/login?next=' + esc(next) + '">重新登录</a>';
  el.querySelector("a")?.addEventListener("click", (ev) => { ev.preventDefault(); go(); });
  host.insertBefore(el, host.firstChild);
}

function handleApiErr(prefix: string, e: unknown): void {
  if (isAuthError(e)) {
    notifyAuthExpired();
    return;
  }
  C.toast(prefix + errorMessage(e), { error: true });
}

// ---------- in-page filter (rows + level 0–2 cards) ----------
const filter = document.getElementById("entry-filter") as HTMLInputElement | null;
const filterEmpty = document.getElementById("br-filter-empty");
const filterClear = document.getElementById("br-filter-clear");

function applyFilter(): void {
  if (!filter) return;
  const q = filter.value.trim().toLowerCase();
  const targets = document.querySelectorAll<HTMLElement>("#entries .frow[data-name], #br-cards [data-card]");
  let visible = 0;
  targets.forEach((row) => {
    const name = (row.getAttribute("data-name") || "").toLowerCase();
    const show = !q || name.indexOf(q) >= 0;
    row.style.display = show ? "" : "none";
    if (show) visible++;
  });
  if (filterEmpty) filterEmpty.hidden = !(q && targets.length > 0 && visible === 0);
}

if (filter) {
  filter.addEventListener("input", applyFilter);
  filter.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && filter.value) {
      filter.value = "";
      applyFilter();
    }
  });
}
if (filterClear && filter) {
  filterClear.addEventListener("click", () => {
    filter.value = "";
    applyFilter();
    filter.focus();
  });
}

// ---------- level 1: newest batch first + 「最新」 ----------
const batchBox = document.getElementById("br-cards");
const batchCards = batchBox ? Array.from(batchBox.querySelectorAll<HTMLElement>(".br-batch[data-name]")) : [];
if (batchBox && batchCards.length) {
  const coll = typeof Intl !== "undefined" && Intl.Collator ? new Intl.Collator("zh-CN", { numeric: true, sensitivity: "base" }) : null;
  batchCards.sort((a, b) => {
    const x = a.getAttribute("data-name") || "";
    const y = b.getAttribute("data-name") || "";
    return coll ? coll.compare(y, x) : y > x ? 1 : y < x ? -1 : 0;
  });
  batchCards.forEach((c) => batchBox.appendChild(c));
  batchCards.forEach((c, i) => {
    const tag = c.querySelector<HTMLElement>(".br-new");
    if (tag) tag.hidden = !(i === 0 && batchCards.length > 1);
  });
}

// ---------- header recent update ----------
const recentEl = document.getElementById("br-recent");
if (recentEl) {
  let maxMod = "";
  document.querySelectorAll<HTMLElement>("#br-cards [data-card][data-mod]").forEach((c) => {
    const m = c.getAttribute("data-mod") || "";
    if (m > maxMod) maxMod = m;
  });
  const recentT = document.getElementById("br-recent-t");
  if (maxMod && recentT) {
    recentT.textContent = maxMod.slice(0, 16);
    recentEl.hidden = false;
  }
}

// ---------- file row type icons ----------
const FT_BY_EXT: Record<string, string> = {
  zip: "zip", jar: "zip", war: "zip", rar: "zip", "7z": "zip", tar: "zip", gz: "zip",
  doc: "doc", docx: "doc", txt: "doc", md: "doc",
  xls: "xls", xlsx: "xls", csv: "xls",
  pdf: "pdf", exe: "exe", msi: "exe", bat: "exe", sh: "exe",
};

function decorateRows(scope?: ParentNode): void {
  (scope || document).querySelectorAll<HTMLElement>("#entries .frow[data-name]:not([data-dir])").forEach((row) => {
    const name = row.getAttribute("data-name") || "";
    const dot = name.lastIndexOf(".");
    if (dot < 0) return;
    const ft = FT_BY_EXT[name.slice(dot + 1).toLowerCase()];
    if (!ft) return;
    const tile = row.querySelector<HTMLElement>(".tile[data-ft]");
    if (!tile) return;
    tile.setAttribute("data-ft", ft);
    tile.innerHTML = C.icon("ft-" + ft);
  });
}
decorateRows();

if (pageCSRF) {
  initAuthenticatedBrowse();
}

function initAuthenticatedBrowse(): void {
  // ---------- K2 menu focus return ----------
  const moreBtn = document.getElementById("btn-more") as HTMLButtonElement | null;
  const moreMenu = document.getElementById("more-menu");

  function menuButtonOf(el: Element | null): HTMLElement | null {
    const wrap = el?.closest(".menu-wrap");
    const menu = el?.closest(".menu");
    return wrap && menu ? wrap.querySelector<HTMLElement>("[data-menu-btn], .user-chip") : null;
  }

  function confirmFrom(trigger: Element | null, opts: Record<string, unknown>): Promise<unknown> {
    const back = menuButtonOf(trigger) || (trigger as HTMLElement | null) || null;
    if (back) opts["returnFocus"] = back;
    return C.confirm(opts).then((ok) => {
      const a = document.activeElement;
      if (back && back.focus && (!a || a === document.body || a.closest(".menu"))) back.focus();
      return ok;
    });
  }

  if (moreBtn && moreMenu) {
    let pickedFromMenu = false;
    moreMenu.addEventListener("click", (e) => {
      if ((e.target as Element | null)?.closest("button, a")) pickedFromMenu = true;
    });
    moreMenu.addEventListener("keydown", (e) => {
      if (e.key === "Escape") moreBtn.focus();
    });
    if (typeof MutationObserver !== "undefined") {
      new MutationObserver((records) => {
        if (!pickedFromMenu) return;
        const closed = records.some((r) =>
          Array.from(r.removedNodes).some((n) => n instanceof Element && n.classList.contains("modal")),
        );
        if (!closed) return;
        pickedFromMenu = false;
        const a = document.activeElement;
        if (!a || a === document.body || a.closest(".menu")) moreBtn.focus();
      }).observe(document.body, { childList: true });
    }
  }

  // ---------- pick files / folder ----------
  const pick = document.getElementById("btn-pick-files");
  const fileInput = document.getElementById("file-input") as HTMLInputElement | null;
  if (pick && fileInput) pick.addEventListener("click", () => fileInput.click());

  const pickDir = document.getElementById("btn-pick-dir");
  const dirInput = document.getElementById("dir-input") as HTMLInputElement | null;
  if (pickDir && dirInput) pickDir.addEventListener("click", () => dirInput.click());

  // ---------- inline create folder (docs/design-system.md §4) ----------
  const mkdirBtn = document.getElementById("btn-mkdir") as HTMLButtonElement | null;
  if (mkdirBtn) {
    mkdirBtn.addEventListener("click", () => openInlineMkdir(mkdirBtn));
  }

  function openInlineMkdir(trigger: HTMLButtonElement): void {
    const existing = document.getElementById("br-newdir-bar");
    if (existing) {
      existing.querySelector<HTMLInputElement>("input")?.focus();
      return;
    }
    const dirDepth = cfg.dir ? cfg.dir.split("/").length : 0;
    const isTypeLevel = dirDepth === 2;
    const placeholder = isTypeLevel ? "正式版本 或 功能版本" : "可用中文、英文、数字，如 增量包 V1.2";
    const hint = isTypeLevel
      ? "当前目录为类型层，名称只能是「正式版本」或「功能版本」"
      : "不能包含 \\ / : * ? \" < > |，不能以 . 开头或结尾";

    const bar = document.createElement("div");
    bar.id = "br-newdir-bar";
    bar.className = "br-newdir";
    bar.innerHTML =
      '<div class="br-newdir-row">' +
        '<span class="tile tile-sm" data-ft="folder" aria-hidden="true">' + C.icon("folder") + "</span>" +
        '<label class="field br-newdir-field">' +
          '<input type="text" id="mk-name" class="sans" autocomplete="off" aria-label="新建文件夹名称" placeholder="' + esc(placeholder) + '">' +
        "</label>" +
        '<button type="button" class="btn btn-sm btn-primary" id="btn-mk-submit">创建</button>' +
        '<button type="button" class="btn btn-sm btn-ghost" id="btn-mk-cancel">取消</button>' +
      "</div>" +
      '<div class="br-newdir-hint" id="mk-hint" aria-live="polite">' + esc(hint) + "</div>";

    const slot = document.getElementById("br-newdir-slot");
    if (slot) {
      slot.hidden = false;
      slot.appendChild(bar);
    } else {
      const anchor = document.getElementById("entries") || document.getElementById("jfrog-box") || document.querySelector("main.container");
      anchor?.parentNode?.insertBefore(bar, anchor);
    }

    const input = bar.querySelector<HTMLInputElement>("#mk-name")!;
    const field = bar.querySelector<HTMLElement>(".br-newdir-field")!;
    const submitBtn = bar.querySelector<HTMLButtonElement>("#btn-mk-submit")!;
    const cancelBtn = bar.querySelector<HTMLButtonElement>("#btn-mk-cancel")!;
    const hintEl = bar.querySelector<HTMLElement>("#mk-hint")!;
    const returnEl = menuButtonOf(trigger) || trigger;
    let busy = false;

    const close = () => {
      bar.remove();
      if (slot && !slot.children.length) slot.hidden = true;
      returnEl.focus();
    };

    const setErr = (msg: string) => {
      field.classList.toggle("is-invalid", Boolean(msg));
      hintEl.textContent = msg || hint;
      hintEl.classList.toggle("is-err", Boolean(msg));
    };

    const submit = async () => {
      if (busy) return;
      const name = input.value.trim();
      if (!name) {
        setErr("请输入文件夹名称");
        input.focus();
        return;
      }
      if (isTypeLevel && name !== "正式版本" && name !== "功能版本") {
        setErr("类型层名称只能是「正式版本」或「功能版本」");
        input.focus();
        return;
      }
      busy = true;
      submitBtn.disabled = true;
      submitBtn.textContent = "创建中…";
      const path = (cfg.dir ? cfg.dir + "/" : "") + name;
      try {
        await postJSON("/api/mkdir", pageCSRF, { path });
        C.toast("已新建文件夹「" + name + "」");
        bar.remove();
        if (slot && !slot.children.length) slot.hidden = true;
        window.setTimeout(() => window.location.reload(), 450);
      } catch (e) {
        busy = false;
        submitBtn.disabled = false;
        submitBtn.textContent = "创建";
        if (isAuthError(e)) {
          notifyAuthExpired();
        } else {
          setErr(errorMessage(e));
        }
      }
    };

    input.addEventListener("input", () => { if (field.classList.contains("is-invalid")) setErr(""); });
    input.addEventListener("blur", () => {
      const v = input.value.trim();
      if (v && isTypeLevel && v !== "正式版本" && v !== "功能版本") {
        setErr("类型层名称只能是「正式版本」或「功能版本」");
      }
    });
    input.addEventListener("keydown", (e) => {
      if (e.key === "Enter") { e.preventDefault(); void submit(); }
      if (e.key === "Escape") { e.preventDefault(); close(); }
    });
    submitBtn.addEventListener("click", () => void submit());
    cancelBtn.addEventListener("click", close);
    input.focus();
  }

  // ---------- row delete with undo ----------
  const BLOCK_TITLE: Record<string, string> = {
    sealed: "已封版，不能删除",
    delete_blocked: "现在不能删除",
    bad_request: "不能删除",
  };

  function showBlocked(name: string, items: BlockerItem[]): Promise<unknown> {
    const codes = items.map((b) => b.code || "");
    const title =
      (codes.includes("sealed")
        ? BLOCK_TITLE["sealed"]
        : codes.includes("bad_request") && codes.length === 1
          ? BLOCK_TITLE["bad_request"]
          : BLOCK_TITLE["delete_blocked"]) + "「" + name + "」";
    return C.confirm({
      title,
      cons: items.map((b) => b.text),
      noCancel: true,
      confirmText: "知道了",
    });
  }

  function isDeleteBlocked(e: unknown): boolean {
    const c = errorCode(e) || C.code(e);
    return ["delete_blocked", "conflict", "production", "publishing", "remote_not_empty", "remote_unknown"].includes(c) || C.isDeleteRefusal(e);
  }

  async function deleteVersionFolder(btn: HTMLElement, path: string, name: string): Promise<void> {
    let busyToast: (() => void) | undefined;
    const endBusyToast = () => { if (busyToast) { busyToast(); busyToast = undefined; } };
    try {
      const prep = await postJSON<DeletePrepareResp>("/api/delete/prepare", pageCSRF, { path });
      let blockers = C.blockerItems(prep.preview?.blockers ?? prep.blockers);
      if (blockers.length || !prep.token) {
        if (!blockers.length) blockers = [{ code: "delete_blocked", text: "服务器没有给出删除令牌，请稍后再试" }];
        await showBlocked(name, blockers);
        return;
      }
      const pv = prep.preview || {};
      const count = pv.file_count ?? prep.file_count ?? 0;
      const keep = pv.trash_retention_days ? "回收区保留 " + pv.trash_retention_days + " 天，期间可以恢复。" : "删除后保留一段时间，期间可以恢复。";
      const cons = ["里面共有 " + count + " 个文件，一并移入回收区。", keep]
        .concat(pv.reseal_note ? [pv.reseal_note] : [])
        .concat(pv.remote_note ? [pv.remote_note] : []);
      const confirmTarget = prep.name || name;

      const res = (await C.confirm({
        title: "删除版本文件夹「" + name + "」？",
        level: 3,
        cons,
        bodyHtml:
          '<div class="lf br-reason-wrap">' +
          '<label for="vr-delete-reason">删除原因（必填）</label>' +
          '<span class="field"><textarea id="vr-delete-reason" class="sans" rows="2" placeholder="请填写删除原因（将写入审计日志）"></textarea></span>' +
          "</div>",
        confirmText: "删除本版本",
        danger: true,
        requireText: confirmTarget,
        onOpen: (modal: HTMLElement, okBtn: HTMLButtonElement) => {
          const typeInput = modal.querySelector<HTMLInputElement>("#vr-confirm-type");
          const reasonInput = modal.querySelector<HTMLTextAreaElement>("#vr-delete-reason");
          const syncOk = () => {
            const textOk = !typeInput || typeInput.value === confirmTarget;
            const reasonOk = Boolean(reasonInput && reasonInput.value.trim().length > 0);
            okBtn.disabled = !(textOk && reasonOk);
          };
          typeInput?.addEventListener("input", syncOk);
          reasonInput?.addEventListener("input", syncOk);
          syncOk();
        },
        onConfirm: (modal: HTMLElement) => {
          const reasonInput = modal.querySelector<HTMLTextAreaElement>("#vr-delete-reason");
          const reason = reasonInput ? reasonInput.value.trim() : "";
          return reason ? { reason } : false;
        },
      })) as { reason?: string } | null;

      if (!res?.reason) return;
      const delResp = await postJSON<{ task_id?: string }>("/api/delete", pageCSRF, {
        path,
        token: prep.token,
        confirm_name: confirmTarget,
        reason: res.reason,
      });
      if (delResp.task_id) {
        busyToast = C.toast("正在删除并重新封版「" + name + "」…", { icon: "trash", tone: "idle", ms: 600000 });
        await C.waitSealTask(delResp.task_id);
      }
      endBusyToast();
      btn.closest(".frow")?.remove();
      C.toast("已移入回收区");
      window.setTimeout(() => window.location.reload(), 600);
    } catch (e) {
      endBusyToast();
      if (isAuthError(e)) { notifyAuthExpired(); return; }
      const c = errorCode(e) || C.code(e);
      if (isDeleteBlocked(e) || c === "sealed") {
        await showBlocked(name, [{ code: c === "sealed" ? "sealed" : "delete_blocked", text: errorMessage(e) }]);
        return;
      }
      C.toast("删除失败：" + errorMessage(e), { error: true });
    }
  }

  function bindDelete(btn: HTMLElement): void {
    btn.addEventListener("click", () => {
      const path = btn.getAttribute("data-del-path") || "";
      const name = btn.getAttribute("data-del-name") || "";
      const isDir = btn.getAttribute("data-del-dir") === "1";
      if (btn.getAttribute("data-del-version") === "1") {
        void deleteVersionFolder(btn, path, name);
        return;
      }
      void (async () => {
        try {
          const prep = await postJSON<DeletePrepareResp>("/api/fs/delete/prepare", pageCSRF, { path });
          const blockers = C.blockerItems(prep.preview?.blockers ?? prep.blockers);
          if (blockers.length) {
            await showBlocked(name, blockers);
            return;
          }
          const pv = prep.preview || {};
          const count = pv.file_count ?? prep.file_count ?? 0;
          const keep = pv.trash_retention_days ? "回收区保留 " + pv.trash_retention_days + " 天，期间可以恢复。" : "删除后保留一段时间，期间可以恢复。";
          let ok: unknown;
          if (!isDir) {
            ok = await C.popconfirm(btn, {
              text: "删除文件「" + name + "」？文件会移入回收区。" + keep + (pv.remote_note ? pv.remote_note + "。" : ""),
              confirmText: "删除",
              danger: true,
              label: "删除文件「" + name + "」？",
            });
          } else {
            ok = await C.confirm({
              title: "删除文件夹「" + name + "」？",
              level: 2,
              cons: ["里面共有 " + count + " 个文件，一并移入回收区。", keep].concat(pv.remote_note ? [pv.remote_note] : []),
              confirmText: "移入回收区",
              danger: true,
            });
          }
          if (!ok) return;
          const resp = await postJSON<{ trash_session?: string }>("/api/fs/delete", pageCSRF, { path });
          btn.closest(".frow")?.remove();
          C.toast("已移入回收区", {
            icon: "trash",
            tone: "idle",
            ms: 10000,
            undo: () => {
              void postJSON("/api/trash/restore", pageCSRF, { session: resp.trash_session }).then(
                () => {
                  C.toast("已恢复");
                  window.setTimeout(() => window.location.reload(), 600);
                },
                (err) => handleApiErr("恢复失败：", err),
              );
            },
          });
          afterLocalChange();
        } catch (e) {
          if (isAuthError(e)) { notifyAuthExpired(); return; }
          const c = errorCode(e) || C.code(e);
          if (isDeleteBlocked(e) || c === "sealed") {
            await showBlocked(name, [{ code: c === "sealed" ? "sealed" : "delete_blocked", text: errorMessage(e) }]);
            return;
          }
          C.toast("删除失败：" + errorMessage(e), { error: true });
        }
      })();
    });
  }
  document.querySelectorAll<HTMLElement>("[data-del-path]").forEach(bindDelete);

  // ---------- refreshListing (called by upload.js after uploads land) ----------
  let listingBusy = false;
  let listingAgain = false;
  const refreshListing = async (): Promise<string> => {
    if (listingBusy) { listingAgain = true; return "busy"; }
    listingBusy = true;
    let res = "failed";
    try {
      const doc = await C.fetchPageDoc();
      const cur = document.getElementById("entries");
      const fresh = doc.getElementById("entries");
      if (Boolean(cur) !== Boolean(fresh)) {
        res = "structure";
      } else {
        if (cur && fresh) {
          cur.innerHTML = fresh.innerHTML;
          decorateRows(cur);
          C.retime(cur);
          C.fixUnits(cur);
          cur.querySelectorAll<HTMLElement>("[data-del-path]").forEach(bindDelete);
          C.fillUploaders();
          if (filter && filter.value) applyFilter();
        }
        C.refreshSpaceCap(doc);
        C.recount();
        res = "ok";
      }
    } catch {
      res = "failed";
    } finally {
      listingBusy = false;
    }
    if (listingAgain) {
      listingAgain = false;
      return refreshListing();
    }
    return res;
  };
  C.refreshListing = refreshListing;

  function afterLocalChange(): void {
    void refreshListing();
    C.refreshLayerPage?.();
  }

  // ---------- levels 0–2: space/status fills cards ----------
  const SEAL_TEXT: Record<string, string> = { sealed: "已封版", unsealed: "未封版", sealing: "封版中", abnormal: "封版异常" };
  const SEAL_TONE: Record<string, string> = { sealed: "sealed", unsealed: "pending", sealing: "progress", abnormal: "danger" };
  const SEAL_TIP: Record<string, string> = {
    sealed: "内容已锁定，文件与封版清单一致，可以放心下载。管理员下一步：上传到 JFrog。",
    unsealed: "内容还可以修改。改完在发布页点「封版」，封版后才能上传 JFrog。",
    sealing: "正在计算校验值，期间不能修改；页面可以照常浏览。",
    abnormal: "有文件和封版清单对不上，内容按锁定处理，暂停上传 JFrog。恢复原文件后点「校验完整性」，或整层解封。",
  };

  function sealCap(st: string): string {
    const icon = st === "sealed" ? C.icon("lock") : st === "sealing" ? '<span class="spin-dot"></span>' : st === "abnormal" ? C.icon("alert-triangle") : C.icon("unlock");
    return C.cap(SEAL_TONE[st] || "idle", SEAL_TEXT[st] || st, {
      icon,
      tip: SEAL_TIP[st] || "",
      tipTitle: SEAL_TEXT[st] || "",
    });
  }

  const JF_CAP: Record<string, { tone: string; icon: string }> = {
    in_progress: { tone: "progress", icon: '<span class="spin-dot"></span>' },
    needs_work: { tone: "pending", icon: C.icon("alert") },
  };

  const legacyCount = (l: SpaceLayerStatus): number => {
    const n = Number(l.legacy_seal_count);
    return n > 0 ? Math.floor(n) : 0;
  };

  function rowSealCaps(st: string, legacyN: number): string {
    const legacy = C.cap("legacy", "旧版封版（" + legacyN + " 个）", { icon: C.icon("lock-old") });
    return legacyN > 0 && st === "unsealed" ? legacy : sealCap(st) + (legacyN > 0 ? legacy : "");
  }

  function typeRow(l: SpaceLayerStatus): string {
    const st = l.seal_state || "unsealed";
    const tone = l.name === "正式版本" ? "formal" : "feature";
    return (
      '<a class="type-row" href="' + esc(C.browseHref(l.rel)) + '" data-tone="' + tone + '" data-layer="' + esc(l.rel) + '">' +
      '<span class="bar"></span><div class="grow"><div class="name">' + esc(l.name) + "</div>" +
      '<div class="sub" data-sub></div></div>' +
      '<span class="br-caps" data-caps>' + rowSealCaps(st, legacyCount(l)) + "</span>" +
      '<span class="chev">' + C.icon("chev", "i-sm") + "</span></a>"
    );
  }

  async function fillTypeRow(row: Element, l: SpaceLayerStatus): Promise<void> {
    const subEl = row.querySelector("[data-sub]");
    const capsEl = row.querySelector("[data-caps]");
    let ls: LayerStatusResp | null = null;
    let latest: JFrogLatestResp | null = null;
    await Promise.all([
      postJSON<LayerStatusResp>("/api/seal/layer-status", pageCSRF, { path: l.rel }).then((r) => { ls = r; }, () => {}),
      postJSON<JFrogLatestResp>("/api/jfrog/latest", pageCSRF, { path: l.rel }).then((r) => { latest = r; }, () => {}),
    ]);
    const lsVal = ls as LayerStatusResp | null;
    const latestVal = latest as JFrogLatestResp | null;
    if (lsVal && subEl) {
      const n = (lsVal.folders || []).length;
      subEl.textContent = n + " 个版本" + (typeof lsVal.total_size === "number" ? " · " + C.fmtSize(lsVal.total_size) : "");
    }
    const st = lsVal?.state || l.seal_state || "unsealed";
    let html = rowSealCaps(st, legacyCount(l));
    const jf = latestVal?.layer_summary_key ? JF_CAP[latestVal.layer_summary_key] : undefined;
    if (jf) {
      let text = latestVal?.layer_summary || "";
      if (!text.includes("JFrog")) text = "JFrog " + text;
      html += C.cap(jf.tone, text, { icon: jf.icon });
    }
    if (capsEl) capsEl.innerHTML = html;
  }

  async function fillTypeRows(jobs: Array<{ row: Element; layer: SpaceLayerStatus }>): Promise<void> {
    let i = 0;
    const next = async (): Promise<void> => {
      while (i < jobs.length) {
        const j = jobs[i++]!;
        await fillTypeRow(j.row, j.layer);
      }
    };
    const lanes: Array<Promise<void>> = [];
    for (let k = 0; k < Math.min(4, jobs.length); k++) lanes.push(next());
    await Promise.all(lanes);
  }

  const cardsEl = document.getElementById("br-cards");
  if (cardsEl && (cfg.depth ?? 0) < 3) {
    void postJSON<SpaceStatusResp>("/api/space/status", pageCSRF, {}).then(
      (st) => {
        const batches = st.batches || [];
        if (cfg.depth === 0) {
          const perProject: Record<string, number> = {};
          batches.forEach((b) => { perProject[b.project] = (perProject[b.project] || 0) + 1; });
          cardsEl.querySelectorAll<HTMLElement>(".br-proj[data-name]").forEach((card) => {
            const n = perProject[card.getAttribute("data-name") || ""] || 0;
            const el = card.querySelector("[data-stats]");
            if (el) el.textContent = n ? n + " 个批次" : "空";
          });
        } else if (cfg.depth === 1) {
          const byRel: Record<string, (typeof batches)[number]> = {};
          batches.forEach((b) => { byRel[b.rel] = b; });
          const jobs: Array<{ row: Element; layer: SpaceLayerStatus }> = [];
          cardsEl.querySelectorAll<HTMLElement>(".br-batch[data-rel]").forEach((card) => {
            const b = byRel[card.getAttribute("data-rel") || ""];
            const types = card.querySelector("[data-types-for]");
            const stats = card.querySelector("[data-stats]");
            if (stats && b && typeof b.size === "number") stats.textContent = C.fmtSize(b.size);
            if (!types) return;
            const layers = (b?.layers || []).slice().sort((x, y) => (x.name === "正式版本" ? 0 : 1) - (y.name === "正式版本" ? 0 : 1));
            types.innerHTML = layers.length ? layers.map(typeRow).join("") : '<p class="br-note">还没有类型层</p>';
            const rows = types.querySelectorAll(".type-row");
            layers.forEach((l, idx) => { const r = rows[idx]; if (r) jobs.push({ row: r, layer: l }); });
          });
          void fillTypeRows(jobs);
        } else {
          const mine = batches.find((b) => b.rel === cfg.dir);
          (mine?.layers || []).forEach((l) => {
            const capEl = cardsEl.querySelector('[data-seal-for="' + cssEsc(l.rel) + '"]');
            if (capEl) capEl.innerHTML = sealCap(l.seal_state || "unsealed");
            const jf = cardsEl.querySelector<HTMLElement>('[data-jf-for="' + cssEsc(l.rel) + '"]');
            if (jf && l.jfrog_summary) { jf.textContent = "JFrog：" + l.jfrog_summary; jf.hidden = false; }
          });
        }
      },
      (e) => {
        if (isAuthError(e)) notifyAuthExpired();
        cardsEl.querySelectorAll("[data-types-for]").forEach((t) => { t.innerHTML = ""; });
      },
    );
  }

  // ---------- project / batch / type-layer delete ----------
  type SpaceLevel = "project" | "batch" | "layer";
  const LEVEL: Record<SpaceLevel, { type: string; url: string; kind: string }> = {
    project: { type: "项目", url: "/api/space/delete-project", kind: "project_blocked" },
    batch: { type: "批次", url: "/api/space/delete-batches", kind: "batch_preview_blocked" },
    layer: { type: "类型层", url: "/api/space/delete-layer", kind: "layer_blocked" },
  };
  const outcomeEl = document.getElementById("delete-outcome");
  let lastTrigger: HTMLElement | null = null;

  function setOutcome(html: string): void {
    if (!outcomeEl) return;
    outcomeEl.innerHTML = html || "";
    if (!html) return;
    const first = outcomeEl.querySelector<HTMLElement>("[data-outcome-close]");
    outcomeEl.scrollIntoView?.({ block: "nearest" });
    first?.focus();
  }

  if (outcomeEl) {
    outcomeEl.addEventListener("click", (e) => {
      if (!(e.target as Element | null)?.closest("[data-outcome-close]")) return;
      outcomeEl.innerHTML = "";
      const back = lastTrigger && document.contains(lastTrigger) ? (menuButtonOf(lastTrigger) || lastTrigger) : null;
      back?.focus();
    });
  }

  function rowBlockers(row: DeletePreviewRow | null): BlockerItem[] {
    let list = C.blockerItems(row?.blockers);
    if (!list.length && row?.blocker) list = [{ code: "delete_blocked", text: row.blocker }];
    return list;
  }

  const reasonRows = (list: BlockerItem[]): string =>
    '<ul class="outcome-rows">' + list.map((b) => '<li data-code="' + esc(b.code || "") + '"><span class="o-why">' + esc(b.text) + "</span></li>").join("") + "</ul>";

  function resultsCard(rel: string, name: string, ok: boolean, why: string): string {
    return C.outcomeCard({
      kind: "results",
      tone: ok ? "sealed" : "pending",
      title: "删除结果",
      closeLabel: "关闭删除结果",
      bodyHtml:
        '<ul class="outcome-rows"><li data-rel="' + esc(rel) + '" data-ok="' + (ok ? "1" : "0") + '"><span class="o-name">' + esc(name) + "</span>" +
        (ok
          ? C.cap("sealed", "已移入回收区", { icon: C.icon("check", "i-sm") })
          : C.cap("danger", "未删除", { icon: C.icon("x", "i-sm") }) + '<span class="o-why">' + esc(why) + "</span>") +
        "</li></ul>" +
        (ok ? '<p class="muted t13">保留期内可以在<a href="/settings/space">空间管理</a>的回收区恢复；恢复后其下类型层为未封版。</p>' : ""),
    });
  }

  function batchBlockedCard(blocked: BatchBlockedItem[]): string {
    return C.outcomeCard({
      kind: "batch_blocked",
      blocked: true,
      title: "以下 " + blocked.length + " 项刚刚变为不可删除，整批未删除",
      bodyHtml:
        '<ul class="outcome-rows">' +
        blocked.map((b) => {
          const why = b.reason || C.blockerItems(b.blockers)[0]?.text || "";
          return '<li data-rel="' + esc(b.path) + '" data-code="' + esc(b.code || "") + '"><span class="o-name">' + esc(b.path) + '</span><span class="o-why">' + esc(why) + "</span></li>";
        }).join("") +
        '</ul><p class="muted t13">所选批次当前不能删除，什么也没有删。</p>',
    });
  }

  function afterDeleted(rel: string): void {
    if (rel === cfg.dir) {
      window.setTimeout(() => { window.location.href = C.browseHref(rel.split("/").slice(0, -1).join("/")); }, 1600);
      return;
    }
    cardsEl?.querySelector('[data-card][data-rel="' + cssEsc(rel) + '"]')?.remove();
    C.recount();
    C.refreshChrome();
  }

  let deleting = false;
  async function spaceDelete(level: SpaceLevel, rel: string, name: string, trigger: HTMLElement): Promise<void> {
    if (deleting) return;
    deleting = true;
    lastTrigger = trigger;
    if (outcomeEl) outcomeEl.innerHTML = "";
    const L = LEVEL[level];
    try {
      let row: DeletePreviewRow = {};
      try {
        const p = await postJSON<{ batches?: DeletePreviewRow[] }>("/api/space/delete-preview", pageCSRF, { batches: [rel] });
        const found = (p.batches || []).find((r) => r.rel === rel) || null;
        const list = rowBlockers(found);
        if (list.length) {
          setOutcome(C.outcomeCard({ kind: L.kind, blocked: true, title: L.type + "「" + name + "」现在不能删除", bodyHtml: reasonRows(list) }));
          return;
        }
        row = found || {};
      } catch (e) {
        if (isAuthError(e)) { notifyAuthExpired(); return; }
      }

      const what = row.type || L.type;
      const need = row.name || name;
      const size = typeof row.total_size === "number" ? row.total_size : row.size_bytes;
      const cons: string[] = [
        typeof row.file_count === "number"
          ? "里面共有 " + row.file_count + " 个文件" + (typeof size === "number" ? "（" + C.fmtSize(size) + "）" : "") + "，一并移入回收区。"
          : "整个" + what + "移入回收区。",
      ];
      if (level === "project") cons.push("删除项目会连带其下全部批次。");
      if ((row.sealed_layers ?? 0) > 0) cons.push("其中有 " + row.sealed_layers + " 个已封版类型层：整删是允许的例外，不要求先解封，封版记录归档。");
      cons.push(
        (row.trash_retention_days ? "回收区保留 " + row.trash_retention_days + " 天，期间可以恢复。" : "删除后先进回收区，期间可以恢复。") +
        (row.restore_note ? row.restore_note + "。" : ""),
      );
      cons.push(row.remote_note || "本地删除不影响 JFrog 上已上传的内容。");

      const ok = await confirmFrom(trigger, {
        title: "删除" + what + "「" + need + "」？",
        level: 3,
        cons,
        confirmText: "删除" + what,
        danger: true,
        requireText: need,
      });
      if (!ok) return;

      const body = level === "batch" ? { batches: [rel], confirm: need } : { path: rel, confirm: need };
      try {
        const resp = await postJSON<{ results?: Record<string, string> }>(L.url, pageCSRF, body);
        const why = level === "batch" && resp.results ? resp.results[rel] : "ok";
        const done = why === undefined || why === "ok";
        setOutcome(resultsCard(rel, need, done, done ? "" : why));
        if (done) afterDeleted(rel);
      } catch (e) {
        if (isAuthError(e)) { notifyAuthExpired(); return; }
        const c = errorCode(e) || C.code(e);
        if (c === "batch_blocked") {
          const blocked = (e instanceof ApiError ? (e.body as { blocked?: BatchBlockedItem[] } | null)?.blocked : undefined) ?? [];
          setOutcome(batchBlockedCard(blocked));
          return;
        }
        if (isDeleteBlocked(e)) { setOutcome(resultsCard(rel, need, false, errorMessage(e))); return; }
        if (c === "confirm_mismatch") {
          setOutcome(C.outcomeCard({ kind: "error", blocked: true, title: "确认文字不一致，未删除", bodyHtml: '<p class="o-why">' + esc(errorMessage(e)) + "</p>" }));
          return;
        }
        setOutcome(C.outcomeCard({ kind: "error", blocked: true, title: "删除" + what + "失败", bodyHtml: '<p class="o-why">' + esc(errorMessage(e)) + "</p>" }));
      }
    } finally {
      deleting = false;
    }
  }

  document.addEventListener("click", (e) => {
    const b = (e.target as Element | null)?.closest<HTMLElement>("[data-space-del]");
    if (!b) return;
    const lvl = b.getAttribute("data-space-del") as SpaceLevel;
    if (lvl in LEVEL) {
      void spaceDelete(lvl, b.getAttribute("data-del-rel") || "", b.getAttribute("data-del-name") || "", b);
    }
  });

  const deleteLayerBtn = document.getElementById("btn-delete-layer") as HTMLElement | null;
  if (deleteLayerBtn && cfg.dir) {
    deleteLayerBtn.addEventListener("click", () => {
      void spaceDelete("layer", cfg.dir || "", cfg.layerName || (cfg.dir || "").split("/").pop() || "", deleteLayerBtn);
    });
  }

  // ---------- version-folder page: 20s layer state & JFrog capsule polling ----------
  if (cfg.depth === 4 && cfg.layer && cfg.typeValid) {
    const folder = (cfg.dir || "").split("/").pop() || "";
    const capEl = document.getElementById("vf-jfrog-cap");
    const checkVersionPage = () => {
      if (C.hasPendingReload() && C.flushPendingReload()) return;
      void postJSON<LayerStatusResp>("/api/seal/layer-status", pageCSRF, { path: cfg.layer }).then(
        (st) => {
          const renderedFrozen = cfg.layerState !== "unsealed";
          if (Boolean(st.frozen) === renderedFrozen) return;
          const key = "vr-frozen-reload:" + (cfg.dir || "");
          let last = 0;
          try { last = Number(sessionStorage.getItem(key)) || 0; } catch { /* ignore */ }
          if (Date.now() - last < 15000) return;
          C.autoReload("layer-frozen", () => {
            try { sessionStorage.setItem(key, String(Date.now())); } catch { /* ignore */ }
            C.toast("所属类型层的封版状态已变化，正在刷新本页");
          }, 900);
        },
        () => {},
      );
      if (capEl) {
        void postJSON<JFrogLatestResp>("/api/jfrog/latest", pageCSRF, { path: cfg.layer }).then(
          (l) => {
            const fs = (l.folder_status || []).find((f) => f.name === folder);
            const text = fs?.status_text;
            if (!text || !fs) return;
            const KEY_TONE: Record<string, string> = { uploaded: "uploaded", blocked: "danger", failed_retry: "danger", extra: "extra", stopped: "pending", stale: "pending" };
            const TEXT_TONE: Record<string, string> = { "失败（无法判定）": "danger", "已中断": "pending" };
            const tone = fs.active_phase ? "progress" : (fs.status_key && KEY_TONE[fs.status_key]) || TEXT_TONE[text] || "idle";
            capEl.setAttribute("data-tone", tone);
            capEl.textContent = "JFrog：" + text;
            if (fs.last_result) { capEl.setAttribute("data-tip", fs.last_result); capEl.setAttribute("tabindex", "0"); }
            capEl.hidden = false;
          },
          () => {},
        );
      }
    };
    checkVersionPage();
    window.setInterval(() => { if (!document.hidden) checkVersionPage(); }, 20000);
    document.addEventListener("visibilitychange", () => { if (!document.hidden) checkVersionPage(); });
  }
}
