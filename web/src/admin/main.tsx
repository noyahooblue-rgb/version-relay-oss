// Redesign v2 visual pass: 版本管理员 (/admin/users).
//
// Follows docs/design-system.md:
// - Single primary workspace card (.adm-main) for accounts with inline search
//   filter, count pill, and the view's sole .btn-primary (新增版本管理员).
// - Secondary .adm-tokens card for Open API v1 tokens with collapsible create
//   form (.field .suffix for TTL days, .check scope controls, one-time copyable
//   plaintext banner, and confirmed revoke).
// - Full keyboard & focus parity: row menus delegate closeAllMenus, Esc closes
//   menus/dialogs and returns focus, S8 duplicate-name warning without blocking,
//   last-admin guard on disable/delete/demote, 12-char gate on password reset,
//   Level-3 typed-login confirmation on delete, and 401 isAuthError recovery.

import { render } from "preact";
import { useCallback, useEffect, useMemo, useRef, useState } from "preact/hooks";
import { ApiError, errorMessage, isAuthError, postJSON } from "../lib/api";
import { Icon } from "../lib/icons";
import type {
  AdminTokenCreateResp,
  AdminTokensListResp,
  AdminUser,
  AdminUsersListResp,
  ApiTokenRecord,
  UserRole,
} from "./types";

type VRCBridge = {
  fmtTime?: (t?: string) => string;
  toast?: (msg: string, opts?: { error?: boolean }) => void;
  closeAllMenus?: (except?: Element | null) => void;
};

const vrc = (): VRCBridge => (window as unknown as { VRC?: VRCBridge }).VRC || {};
const fmtTime = (t?: string): string => {
  if (!t) return "";
  const fn = vrc().fmtTime;
  return fn ? fn(t) : t;
};
const toast = (msg: string, opts?: { error?: boolean }): void => {
  vrc().toast?.(msg, opts);
};

const LAST_ADMIN_REASON = "最后一个系统管理员不能被禁用、删除或降级";
const SCOPE_OPTIONS: ReadonlyArray<readonly [string, string, string]> = [
  ["read", "read", "只读查询"],
  ["ingest", "ingest", "上传入库"],
  ["seal", "seal", "封版"],
  ["publish", "publish", "可触发推送 JFrog"],
];

function loginHref(): string {
  return "/login?next=" + encodeURIComponent(window.location.pathname || "/admin/users");
}

function statusOf(u: AdminUser): string {
  return u.status || "正常";
}

function orderedUsers(list: AdminUser[]): AdminUser[] {
  return list.slice().sort((a, b) => {
    if (Boolean(a.self) !== Boolean(b.self)) return a.self ? -1 : 1;
    const x = String(a.login || "");
    const y = String(b.login || "");
    return x < y ? -1 : x > y ? 1 : 0;
  });
}

function copyText(text: string): Promise<boolean> {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    return navigator.clipboard.writeText(text).then(
      () => true,
      () => fallbackCopy(text),
    );
  }
  return Promise.resolve(fallbackCopy(text));
}

function fallbackCopy(text: string): boolean {
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

function StatusCapsule({ u }: { u: AdminUser }) {
  const st = statusOf(u);
  const tone = st === "正常" ? "sealed" : st === "已锁定" ? "danger" : "idle";
  const iconName = st === "正常" ? "check-circle" : st === "已锁定" ? "lock" : "eye-off";
  const tip = st === "已锁定" && u.locked_until ? "锁定至 " + fmtTime(u.locked_until) : undefined;
  return (
    <span
      class="cap"
      data-tone={tone}
      tabIndex={tip ? 0 : undefined}
      data-tip={tip}
      data-tip-title={tip ? "已锁定" : undefined}
      title={tip}
    >
      <Icon name={iconName} />
      {st}
    </span>
  );
}

type ModalState =
  | { kind: "reset"; user: AdminUser }
  | { kind: "toggle-disabled"; user: AdminUser; disable: boolean }
  | { kind: "delete-user"; user: AdminUser }
  | { kind: "revoke-token"; token: ApiTokenRecord };

function AdminApp({ csrf }: { csrf: string }) {
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [loading, setLoading] = useState(true);
  const [reqErr, setReqErr] = useState<{ kind: "auth" | "forbidden" | "err"; title: string; detail: string } | null>(null);
  const [filter, setFilter] = useState("");
  const [openMenuLogin, setOpenMenuLogin] = useState<string | null>(null);

  // User create/edit sheet state
  const [sheetOpen, setSheetOpen] = useState(false);
  const [editingUser, setEditingUser] = useState<AdminUser | null>(null);
  const [fName, setFName] = useState("");
  const [fLogin, setFLogin] = useState("");
  const [fPass, setFPass] = useState("");
  const [fRole, setFRole] = useState<UserRole>("manager");
  const [sheetErr, setSheetErr] = useState("");
  const [sheetBusy, setSheetBusy] = useState(false);

  // Action modal state
  const [modal, setModal] = useState<ModalState | null>(null);
  const [modalBusy, setModalBusy] = useState(false);
  const [modalErr, setModalErr] = useState("");
  const [resetPw, setResetPw] = useState("");
  const [deleteTyped, setDeleteTyped] = useState("");
  const [copiedLogin, setCopiedLogin] = useState(false);

  // API tokens state
  const [tokens, setTokens] = useState<ApiTokenRecord[]>([]);
  const [tokLoading, setTokLoading] = useState(true);
  const [tokLoadErr, setTokLoadErr] = useState("");
  const [tokFormOpen, setTokFormOpen] = useState(false);
  const [tokName, setTokName] = useState("");
  const [tokIps, setTokIps] = useState("");
  const [tokTtl, setTokTtl] = useState("90");
  const [tokScopes, setTokScopes] = useState<string[]>(["read"]);
  const [tokBusy, setTokBusy] = useState(false);
  const [tokErr, setTokErr] = useState("");
  const [createdPlain, setCreatedPlain] = useState("");
  const [copiedToken, setCopiedToken] = useState(false);

  const rootRef = useRef<HTMLDivElement | null>(null);
  const nameInputRef = useRef<HTMLInputElement | null>(null);
  const resetInputRef = useRef<HTMLInputElement | null>(null);
  const deleteInputRef = useRef<HTMLInputElement | null>(null);
  const returnFocusRef = useRef<{ login?: string; sel?: string; el?: HTMLElement | null } | null>(null);
  const newBtnRef = useRef<HTMLButtonElement | null>(null);

  const activeAdminCount = useMemo(
    () => users.filter((u) => u.role === "admin" && statusOf(u) !== "已禁用").length,
    [users],
  );
  const isLastAdmin = useCallback(
    (u: AdminUser): boolean => u.role === "admin" && statusOf(u) !== "已禁用" && activeAdminCount <= 1,
    [activeAdminCount],
  );

  const settleFocus = useCallback(() => {
    const target = returnFocusRef.current;
    returnFocusRef.current = null;
    if (!target) return;
    requestAnimationFrame(() => {
      if (target.login && rootRef.current) {
        const esc = window.CSS && window.CSS.escape ? window.CSS.escape(target.login) : target.login;
        const row = rootRef.current.querySelector(`.adm-row[data-login="${esc}"]`);
        const btn =
          (row && target.sel ? (row.querySelector(target.sel) as HTMLElement | null) : null) ||
          (row ? (row.querySelector("[data-menu-btn]") as HTMLElement | null) : null);
        if (btn) {
          btn.focus();
          return;
        }
      }
      if (target.el && document.contains(target.el)) {
        target.el.focus();
      }
    });
  }, []);

  const loadUsers = useCallback(async () => {
    setLoading(true);
    setReqErr(null);
    try {
      const resp = await postJSON<AdminUsersListResp>("/api/admin/users/list", csrf, {});
      setUsers(resp.users || []);
    } catch (e) {
      if (isAuthError(e)) {
        setReqErr({
          kind: "auth",
          title: "登录已失效",
          detail: "账号信息已修改或会话已过期，请重新登录后继续管理。",
        });
      } else if (e instanceof ApiError && e.status === 403) {
        setReqErr({
          kind: "forbidden",
          title: "仅系统管理员可访问",
          detail: errorMessage(e) || "当前账号没有系统管理员权限。",
        });
      } else {
        setReqErr({
          kind: "err",
          title: "加载账号列表失败",
          detail: errorMessage(e) || "请稍后重试。",
        });
      }
    } finally {
      setLoading(false);
    }
  }, [csrf]);

  const loadTokens = useCallback(async () => {
    setTokLoading(true);
    setTokLoadErr("");
    try {
      const resp = await postJSON<AdminTokensListResp>("/api/admin/tokens/list", csrf, {});
      setTokens(resp.tokens || []);
    } catch (e) {
      if (!isAuthError(e)) {
        setTokLoadErr(errorMessage(e) || "令牌列表加载失败");
      }
    } finally {
      setTokLoading(false);
    }
  }, [csrf]);

  useEffect(() => {
    void loadUsers();
    void loadTokens();
  }, [loadUsers, loadTokens]);

  // Close row menus on outside click or Escape
  useEffect(() => {
    if (!openMenuLogin) return;
    const onDocClick = (ev: MouseEvent) => {
      const target = ev.target as HTMLElement | null;
      if (target && target.closest(".adm-menu-wrap")) return;
      setOpenMenuLogin(null);
    };
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key !== "Escape") return;
      const login = openMenuLogin;
      setOpenMenuLogin(null);
      returnFocusRef.current = { login, sel: "[data-menu-btn]" };
      settleFocus();
      ev.stopPropagation();
    };
    document.addEventListener("click", onDocClick);
    document.addEventListener("keydown", onKey, true);
    return () => {
      document.removeEventListener("click", onDocClick);
      document.removeEventListener("keydown", onKey, true);
    };
  }, [openMenuLogin, settleFocus]);

  // Escape for modal / sheet
  useEffect(() => {
    if (!modal && !sheetOpen) return;
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key !== "Escape") return;
      if (modal) {
        if (!modalBusy) {
          setModal(null);
          settleFocus();
        }
        return;
      }
      if (sheetOpen && !sheetBusy) {
        setSheetOpen(false);
        settleFocus();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [modal, modalBusy, sheetOpen, sheetBusy, settleFocus]);

  // Initial focus inside sheet or modal
  useEffect(() => {
    if (sheetOpen) {
      requestAnimationFrame(() => nameInputRef.current?.focus());
    }
  }, [sheetOpen]);

  useEffect(() => {
    if (!modal) return;
    requestAnimationFrame(() => {
      if (modal.kind === "reset") resetInputRef.current?.focus();
      if (modal.kind === "delete-user") deleteInputRef.current?.focus();
    });
  }, [modal]);

  const sortedUsers = useMemo(() => orderedUsers(users), [users]);
  const visibleUsers = useMemo(() => {
    const q = filter.trim().toLowerCase();
    if (!q) return sortedUsers;
    return sortedUsers.filter((u) => {
      const n = (u.display_name || "").toLowerCase();
      const l = (u.login || "").toLowerCase();
      return n.includes(q) || l.includes(q);
    });
  }, [sortedUsers, filter]);

  const dupNameWarn = useMemo(() => {
    const v = fName.trim();
    if (!v) return false;
    return users.some((u) => u.display_name === v && (!editingUser || u.login !== editingUser.login));
  }, [fName, users, editingUser]);

  const openCreateSheet = () => {
    setOpenMenuLogin(null);
    returnFocusRef.current = { el: newBtnRef.current };
    setEditingUser(null);
    setFName("");
    setFLogin("");
    setFPass("");
    setFRole("manager");
    setSheetErr("");
    setSheetOpen(true);
  };

  const openEditSheet = (u: AdminUser, fromMenu: boolean) => {
    setOpenMenuLogin(null);
    returnFocusRef.current = {
      login: u.login,
      sel: fromMenu ? "[data-menu-btn]" : '[data-act="edit"]',
    };
    setEditingUser(u);
    setFName(u.display_name || "");
    setFLogin(u.login);
    setFPass("");
    setFRole(u.role || "manager");
    setSheetErr("");
    setSheetOpen(true);
  };

  const closeSheet = () => {
    if (sheetBusy) return;
    setSheetOpen(false);
    settleFocus();
  };

  const submitSheet = async (ev: Event) => {
    ev.preventDefault();
    setSheetErr("");
    const name = fName.trim();
    if (!name) {
      setSheetErr("姓名必填。");
      nameInputRef.current?.focus();
      return;
    }
    let path = "/api/admin/users/update";
    let body: Record<string, unknown>;
    if (editingUser) {
      body = { login: editingUser.login, display_name: name, role: fRole };
    } else {
      const login = fLogin.trim();
      if (!login) {
        setSheetErr("登录名必填。");
        return;
      }
      if (!fPass) {
        setSheetErr("初始密码必填。");
        return;
      }
      path = "/api/admin/users/create";
      body = { display_name: name, login, password: fPass, role: fRole };
    }
    setSheetBusy(true);
    try {
      await postJSON(path, csrf, body);
      const wasEdit = Boolean(editingUser);
      setSheetOpen(false);
      toast(wasEdit ? "已保存" : "账号已创建");
      await loadUsers();
      settleFocus();
    } catch (e) {
      setSheetErr(errorMessage(e) || "保存失败");
    } finally {
      setSheetBusy(false);
    }
  };

  const handleUnlock = async (u: AdminUser) => {
    setOpenMenuLogin(null);
    returnFocusRef.current = { login: u.login, sel: '[data-act="edit"]' };
    try {
      await postJSON("/api/admin/users/unlock", csrf, { login: u.login });
      toast("已解除锁定");
      await loadUsers();
      settleFocus();
    } catch (e) {
      toast("解锁失败：" + (errorMessage(e) || "操作失败"), { error: true });
      settleFocus();
    }
  };

  const openModal = (next: ModalState, focus?: { login?: string; sel?: string; el?: HTMLElement | null }) => {
    setOpenMenuLogin(null);
    if (focus) returnFocusRef.current = focus;
    setModalErr("");
    setResetPw("");
    setDeleteTyped("");
    setCopiedLogin(false);
    setModal(next);
  };

  const closeModal = () => {
    if (modalBusy) return;
    setModal(null);
    settleFocus();
  };

  const submitModal = async (ev: Event) => {
    ev.preventDefault();
    if (!modal) return;
    setModalErr("");
    setModalBusy(true);
    try {
      if (modal.kind === "reset") {
        if (resetPw.length < 12) {
          setModalErr("新密码长度不能少于 12 位。");
          setModalBusy(false);
          return;
        }
        await postJSON("/api/admin/users/reset-password", csrf, {
          login: modal.user.login,
          password: resetPw,
        });
        setModal(null);
        toast(`已重置「${modal.user.display_name || modal.user.login}」的密码，其全部登录已失效`);
        await loadUsers();
        settleFocus();
      } else if (modal.kind === "toggle-disabled") {
        await postJSON("/api/admin/users/set-disabled", csrf, {
          login: modal.user.login,
          disabled: modal.disable,
        });
        setModal(null);
        toast(modal.disable ? "已禁用" : "已启用");
        await loadUsers();
        settleFocus();
      } else if (modal.kind === "delete-user") {
        if (deleteTyped.trim() !== modal.user.login) {
          setModalErr(`请输入准确的登录名「${modal.user.login}」。`);
          setModalBusy(false);
          return;
        }
        await postJSON("/api/admin/users/delete", csrf, {
          login: modal.user.login,
          confirm_login: modal.user.login,
        });
        returnFocusRef.current = { el: newBtnRef.current };
        setModal(null);
        toast("已删除账号");
        await loadUsers();
        settleFocus();
      } else if (modal.kind === "revoke-token") {
        await postJSON("/api/admin/tokens/revoke", csrf, { id: modal.token.id });
        setModal(null);
        toast("已吊销 API 令牌");
        await loadTokens();
        settleFocus();
      }
    } catch (e) {
      setModalErr(errorMessage(e) || "操作失败");
    } finally {
      setModalBusy(false);
    }
  };

  const toggleRowMenu = (login: string, ev: MouseEvent) => {
    ev.stopPropagation();
    const next = openMenuLogin === login ? null : login;
    if (next) {
      vrc().closeAllMenus?.();
    }
    setOpenMenuLogin(next);
  };

  const toggleScope = (scope: string) => {
    setTokScopes((prev) =>
      prev.includes(scope) ? prev.filter((s) => s !== scope) : [...prev, scope],
    );
  };

  const submitCreateToken = async (ev: Event) => {
    ev.preventDefault();
    setTokErr("");
    const name = tokName.trim();
    if (!name) {
      setTokErr("请填写令牌名称。");
      return;
    }
    if (!tokScopes.length) {
      setTokErr("请至少勾选一项权限档。");
      return;
    }
    const ttl = parseInt(tokTtl, 10) || 90;
    const ips = tokIps
      .trim()
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    setTokBusy(true);
    try {
      const resp = await postJSON<AdminTokenCreateResp>("/api/admin/tokens/create", csrf, {
        name,
        scopes: tokScopes,
        allowed_ips: ips,
        ttl_days: ttl,
      });
      if (resp.plaintext) {
        setCreatedPlain(resp.plaintext);
        setCopiedToken(false);
      }
      setTokName("");
      setTokIps("");
      setTokTtl("90");
      setTokFormOpen(false);
      toast("API 令牌已创建");
      await loadTokens();
    } catch (e) {
      setTokErr(errorMessage(e) || "创建失败");
    } finally {
      setTokBusy(false);
    }
  };

  const activeTokenCount = useMemo(
    () => tokens.filter((tk) => !tk.revoked).length,
    [tokens],
  );

  const sheetIsLastAdmin = Boolean(editingUser && isLastAdmin(editingUser));
  const deleteMismatch =
    modal?.kind === "delete-user" &&
    deleteTyped.length > 0 &&
    deleteTyped.trim() !== modal.user.login;

  return (
    <div ref={rootRef}>
      <section class="card adm-main" aria-label="账号管理">
        <div class="adm-head">
          <div class="adm-head-left">
            <h2 class="adm-title">账号列表</h2>
            {!loading && !reqErr && (
              <span class="adm-pill" id="adm-count">
                {filter.trim()
                  ? `显示 ${visibleUsers.length} / ${users.length}`
                  : `${users.length} 个账号`}
              </span>
            )}
          </div>
          <div class="adm-head-right">
            <span class="field adm-search">
              <Icon name="search" class="adm-search-ic" />
              <input
                type="search"
                class="sans"
                id="adm-filter"
                value={filter}
                placeholder="筛选姓名或登录名…"
                aria-label="筛选姓名或登录名"
                onInput={(e) => setFilter((e.currentTarget as HTMLInputElement).value)}
              />
              {filter && (
                <button
                  type="button"
                  class="adm-search-clear"
                  aria-label="清除筛选"
                  onClick={() => setFilter("")}
                >
                  <Icon name="close" />
                </button>
              )}
            </span>
            <button
              type="button"
              class="btn btn-primary"
              id="btn-new-user"
              ref={newBtnRef}
              onClick={openCreateSheet}
            >
              <Icon name="plus" />
              新增版本管理员
            </button>
          </div>
        </div>

        {loading && (
          <div class="adm-skeleton" aria-busy="true" aria-label="正在加载账号列表">
            {[0, 1, 2, 3].map((idx) => (
              <div class="adm-skel-row" key={idx}>
                <span class="adm-skel-bar adm-skel-w1" />
                <span class="adm-skel-bar adm-skel-w2" />
                <span class="adm-skel-bar adm-skel-w3" />
                <span class="adm-skel-bar adm-skel-w4" />
              </div>
            ))}
          </div>
        )}

        {!loading && reqErr && (
          <div class="adm-state" role="alert">
            <div class="adm-state-ic">
              <Icon name={reqErr.kind === "auth" ? "lock" : "alert"} />
            </div>
            <h3>{reqErr.title}</h3>
            <p class="muted t13">{reqErr.detail}</p>
            <div class="adm-state-acts">
              {reqErr.kind === "auth" ? (
                <a class="btn btn-primary" href={loginHref()}>
                  重新登录
                </a>
              ) : reqErr.kind === "forbidden" ? (
                <a class="btn btn-tinted" href="/">
                  返回版本库
                </a>
              ) : (
                <button type="button" class="btn btn-tinted" onClick={() => void loadUsers()}>
                  重试
                </button>
              )}
            </div>
          </div>
        )}

        {!loading && !reqErr && users.length === 0 && (
          <div class="adm-state">
            <div class="adm-state-ic">
              <Icon name="users" />
            </div>
            <h3>还没有账号</h3>
            <p class="muted t13">点击右上角「新增版本管理员」添加第一个账号。</p>
          </div>
        )}

        {!loading && !reqErr && users.length > 0 && visibleUsers.length === 0 && (
          <div class="adm-state">
            <div class="adm-state-ic">
              <Icon name="search" />
            </div>
            <h3>没有匹配的账号</h3>
            <p class="muted t13">未找到包含「{filter.trim()}」的姓名或登录名。</p>
            <div class="adm-state-acts">
              <button type="button" class="btn btn-tinted btn-sm" onClick={() => setFilter("")}>
                清除筛选
              </button>
            </div>
          </div>
        )}

        {!loading && !reqErr && visibleUsers.length > 0 && (
          <div class="adm-table-wrap">
            <table class="adm-table" aria-label="账号列表">
              <thead>
                <tr>
                  <th scope="col">姓名</th>
                  <th scope="col" class="adm-col-login">登录名</th>
                  <th scope="col" class="adm-col-role">角色</th>
                  <th scope="col">状态</th>
                  <th scope="col" class="adm-col-last">最近登录</th>
                  <th scope="col" class="adm-col-ops">
                    <span class="sr-only">操作</span>
                  </th>
                </tr>
              </thead>
              <tbody id="admin-rows">
                {visibleUsers.map((u) => {
                  const st = statusOf(u);
                  const display = u.display_name || u.login;
                  const lastAdmin = isLastAdmin(u);
                  const menuOpen = openMenuLogin === u.login;
                  return (
                    <tr class="adm-row" data-login={u.login} key={u.login}>
                      <td>
                        <div class="adm-person">
                          <span class="avatar" aria-hidden="true">
                            {display.slice(0, 1).toUpperCase()}
                          </span>
                          <div class="adm-nm">
                            <span class="adm-nm-line">
                              <span class="adm-nm-text">{display}</span>
                              {u.self && <span class="adm-me">你</span>}
                            </span>
                            <span class="adm-sub-login mono">{u.login}</span>
                          </div>
                        </div>
                      </td>
                      <td class="adm-col-login">
                        <span class="mono adm-login-txt">{u.login}</span>
                      </td>
                      <td class="adm-col-role">
                        <span class={"adm-role" + (u.role === "admin" ? " is-sys" : "")}>
                          {u.role === "admin" && <Icon name="key" />}
                          {u.role_label || (u.role === "admin" ? "系统管理员" : "版本管理员")}
                        </span>
                      </td>
                      <td>
                        <StatusCapsule u={u} />
                      </td>
                      <td class="adm-col-last">
                        {u.last_login_at ? (
                          <div class="adm-last">
                            <span>{fmtTime(u.last_login_at)}</span>
                            {u.last_login_ip && <span class="mono muted">{u.last_login_ip}</span>}
                          </div>
                        ) : (
                          <span class="muted">从未登录</span>
                        )}
                      </td>
                      <td class="adm-col-ops">
                        <div class="adm-ops">
                          {st === "已锁定" ? (
                            <button
                              type="button"
                              class="btn btn-sm btn-soft"
                              data-act="unlock"
                              onClick={() => void handleUnlock(u)}
                            >
                              <Icon name="unlock" />
                              解锁
                            </button>
                          ) : (
                            <button
                              type="button"
                              class="btn btn-sm btn-ghost"
                              data-act="edit"
                              onClick={() => openEditSheet(u, false)}
                            >
                              编辑
                            </button>
                          )}
                          <span class="menu-wrap adm-menu-wrap">
                            <button
                              type="button"
                              class="btn btn-ghost btn-sm btn-icon"
                              data-menu-btn
                              aria-haspopup="menu"
                              aria-expanded={menuOpen ? "true" : "false"}
                              aria-label={`「${display}」的更多操作`}
                              data-tip="更多"
                              onClick={(e) => toggleRowMenu(u.login, e as unknown as MouseEvent)}
                            >
                              <Icon name="more" />
                            </button>
                            <div
                              class={"menu glass glass-strong" + (menuOpen ? " is-open" : "")}
                              role="menu"
                            >
                              {st === "已锁定" && (
                                <button
                                  type="button"
                                  role="menuitem"
                                  data-act="edit"
                                  onClick={() => openEditSheet(u, true)}
                                >
                                  <Icon name="edit" />
                                  <span>编辑</span>
                                </button>
                              )}
                              <button
                                type="button"
                                role="menuitem"
                                data-act="reset"
                                onClick={() =>
                                  openModal(
                                    { kind: "reset", user: u },
                                    { login: u.login, sel: "[data-menu-btn]" },
                                  )
                                }
                              >
                                <Icon name="key" />
                                <span>重置密码…</span>
                              </button>
                              {st === "已禁用" ? (
                                <button
                                  type="button"
                                  role="menuitem"
                                  data-act="enable"
                                  onClick={() =>
                                    openModal(
                                      { kind: "toggle-disabled", user: u, disable: false },
                                      { login: u.login, sel: "[data-menu-btn]" },
                                    )
                                  }
                                >
                                  <Icon name="check-circle" />
                                  <span>启用账号</span>
                                </button>
                              ) : (
                                <button
                                  type="button"
                                  role="menuitem"
                                  data-act="disable"
                                  aria-disabled={lastAdmin ? "true" : undefined}
                                  data-tip={lastAdmin ? LAST_ADMIN_REASON : undefined}
                                  onClick={() => {
                                    if (lastAdmin) return;
                                    openModal(
                                      { kind: "toggle-disabled", user: u, disable: true },
                                      { login: u.login, sel: "[data-menu-btn]" },
                                    );
                                  }}
                                >
                                  <Icon name="eye-off" />
                                  <span>
                                    禁用账号…
                                    {lastAdmin && <small>{LAST_ADMIN_REASON}</small>}
                                  </span>
                                </button>
                              )}
                              <hr />
                              <button
                                type="button"
                                role="menuitem"
                                class="danger"
                                data-act="delete"
                                aria-disabled={lastAdmin ? "true" : undefined}
                                data-tip={lastAdmin ? LAST_ADMIN_REASON : undefined}
                                onClick={() => {
                                  if (lastAdmin) return;
                                  openModal(
                                    { kind: "delete-user", user: u },
                                    { login: u.login, sel: "[data-menu-btn]" },
                                  );
                                }}
                              >
                                <Icon name="trash" />
                                <span>
                                  删除账号…
                                  {lastAdmin && <small>{LAST_ADMIN_REASON}</small>}
                                </span>
                              </button>
                            </div>
                          </span>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section class="card section adm-tokens" id="admin-api-tokens" aria-labelledby="admin-tokens-title">
        <div class="adm-tok-head">
          <div class="adm-tok-head-info">
            <div class="adm-head-left">
              <h2 class="adm-title" id="admin-tokens-title">API 令牌</h2>
              {!tokLoading && !tokLoadErr && (
                <span class="adm-pill">{activeTokenCount} 个有效</span>
              )}
            </div>
            <p class="muted t13 adm-tok-sub">
              供 CI/CD 调用 <code>/api/v1/*</code>，明文仅创建时展示一次，请按最小权限勾选权限档。
            </p>
          </div>
          <button
            type="button"
            class="btn btn-tinted btn-sm"
            id="btn-toggle-tok-form"
            aria-expanded={tokFormOpen ? "true" : "false"}
            onClick={() => {
              setTokFormOpen((v) => !v);
              setTokErr("");
            }}
          >
            <Icon name={tokFormOpen ? "close" : "plus"} />
            {tokFormOpen ? "收起" : "新建令牌"}
          </button>
        </div>

        {createdPlain && (
          <div class="adm-tok-plain" id="tok-created-box" role="status">
            <div class="adm-tok-plain-body">
              <span class="adm-tok-plain-label">令牌已创建（仅显示一次，请立即复制保存）：</span>
              <code id="tok-created-plain" class="mono adm-tok-code">
                {createdPlain}
              </code>
            </div>
            <div class="adm-tok-plain-acts">
              <button
                type="button"
                class="btn btn-sm btn-tinted"
                id="btn-copy-token"
                onClick={() => {
                  void copyText(createdPlain).then((ok) => {
                    if (ok) {
                      setCopiedToken(true);
                      toast("令牌已复制到剪贴板");
                    }
                  });
                }}
              >
                <Icon name={copiedToken ? "check" : "copy"} />
                {copiedToken ? "已复制" : "复制"}
              </button>
              <button
                type="button"
                class="btn btn-sm btn-ghost"
                onClick={() => setCreatedPlain("")}
              >
                已知晓
              </button>
            </div>
          </div>
        )}

        {tokFormOpen && (
          <form class="adm-tok-form" id="tok-create-form" onSubmit={submitCreateToken}>
            <div class="adm-tok-grid">
              <label class="lf">
                令牌名称
                <span class="field">
                  <input
                    id="tok-name"
                    class="sans"
                    value={tokName}
                    placeholder="如 release-pilot-bot"
                    maxLength={64}
                    autoComplete="off"
                    onInput={(e) => setTokName((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>
              <label class="lf">
                有效期
                <span class="field">
                  <input
                    id="tok-ttl"
                    type="number"
                    min={1}
                    max={365}
                    value={tokTtl}
                    class="sans"
                    onInput={(e) => setTokTtl((e.currentTarget as HTMLInputElement).value)}
                  />
                  <span class="suffix">天</span>
                </span>
                <span class="note">默认 90 天，最长 365 天</span>
              </label>
              <label class="lf adm-tok-ip-field">
                允许 IP（可选，逗号分隔）
                <span class="field">
                  <input
                    id="tok-ips"
                    class="sans"
                    value={tokIps}
                    placeholder="如 192.0.2.10, 192.0.2.0/24"
                    autoComplete="off"
                    onInput={(e) => setTokIps((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>
            </div>

            <div class="lf adm-scopes-wrap">
              <span>权限档（多选）</span>
              <div class="adm-scopes" id="tok-scopes">
                {SCOPE_OPTIONS.map(([val, code, desc]) => {
                  const checked = tokScopes.includes(val);
                  return (
                    <label class="check adm-scope-item" key={val}>
                      <input
                        type="checkbox"
                        name="tok-scope"
                        value={val}
                        checked={checked}
                        onChange={() => toggleScope(val)}
                      />
                      <svg class="ck" viewBox="0 0 22 22" aria-hidden="true">
                        <rect class="ck-bg" x="1" y="1" width="20" height="20" rx="6" />
                        <path class="ck-mark" d="M6 11.5l3.5 3.5L16 8" />
                      </svg>
                      <span class="adm-scope-label">
                        <code>{code}</code>
                        <span class="muted">{desc}</span>
                      </span>
                    </label>
                  );
                })}
              </div>
              <span class="note">触发推送 JFrog 需同时勾选 seal 与 publish；旧令牌升级后默认不含 publish。</span>
            </div>

            {tokErr && (
              <p class="msg err" id="tok-err" role="alert">
                {tokErr}
              </p>
            )}

            <div class="adm-tok-form-foot">
              <button
                type="submit"
                class="btn btn-tinted"
                id="btn-create-token"
                disabled={tokBusy}
              >
                {tokBusy ? "创建中…" : "创建 API 令牌"}
              </button>
              <button
                type="button"
                class="btn btn-ghost"
                disabled={tokBusy}
                onClick={() => {
                  setTokFormOpen(false);
                  setTokErr("");
                }}
              >
                取消
              </button>
            </div>
          </form>
        )}

        <div id="tok-list" class="adm-tok-list">
          {tokLoading && (
            <div class="adm-tok-loading muted t13">正在加载令牌列表…</div>
          )}
          {!tokLoading && tokLoadErr && (
            <div class="adm-tok-empty">
              <span class="muted t13">{tokLoadErr}</span>
              <button type="button" class="btn btn-sm btn-ghost" onClick={() => void loadTokens()}>
                重试
              </button>
            </div>
          )}
          {!tokLoading && !tokLoadErr && tokens.length === 0 && (
            <div class="adm-tok-empty">
              <span class="muted t13">暂无 API 令牌。</span>
            </div>
          )}
          {!tokLoading && !tokLoadErr && tokens.length > 0 && (
            <div class="adm-table-wrap">
              <table class="adm-table adm-tok-table" aria-label="API 令牌列表">
                <thead>
                  <tr>
                    <th scope="col">名称 / 前缀</th>
                    <th scope="col">权限</th>
                    <th scope="col" class="adm-col-tok-exp">到期 / 最近使用</th>
                    <th scope="col">状态</th>
                    <th scope="col" class="adm-col-ops">
                      <span class="sr-only">操作</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  {tokens.map((tk) => (
                    <tr key={tk.id}>
                      <td>
                        <div class="adm-tok-name">
                          <span class="semibold">{tk.name}</span>
                          <span class="mono muted t12">{tk.prefix || tk.id}</span>
                        </div>
                      </td>
                      <td>
                        <div class="adm-scope-tags">
                          {(tk.scopes || []).map((sc) => (
                            <span class="adm-scope-tag mono" key={sc}>
                              {sc}
                            </span>
                          ))}
                        </div>
                      </td>
                      <td class="adm-col-tok-exp">
                        <div class="adm-last">
                          {fmtTime(tk.expires_at) && <span>到期 {fmtTime(tk.expires_at)}</span>}
                          <span class="muted">
                            {fmtTime(tk.last_used_at)
                              ? "最近使用 " + fmtTime(tk.last_used_at)
                              : "尚未使用"}
                          </span>
                        </div>
                      </td>
                      <td>
                        <span class="cap" data-tone={tk.revoked ? "idle" : "sealed"}>
                          <Icon name={tk.revoked ? "eye-off" : "check-circle"} />
                          {tk.revoked ? "已吊销" : "有效"}
                        </span>
                      </td>
                      <td class="adm-col-ops">
                        {!tk.revoked && (
                          <button
                            type="button"
                            class="btn btn-sm btn-del"
                            data-revoke-tok={tk.id}
                            onClick={(e) =>
                              openModal(
                                { kind: "revoke-token", token: tk },
                                { el: e.currentTarget as HTMLElement },
                              )
                            }
                          >
                            吊销
                          </button>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      </section>

      {/* Create / Edit User Sheet */}
      <div
        class={"scrim" + (sheetOpen ? " is-open" : "")}
        id="user-scrim"
        onClick={closeSheet}
      />
      <section
        class={"sheet glass glass-strong adm-sheet" + (sheetOpen ? " is-open" : "")}
        id="user-sheet"
        role="dialog"
        aria-modal={sheetOpen ? "true" : "false"}
        aria-labelledby="sheet-title"
        aria-hidden={sheetOpen ? "false" : "true"}
      >
        <div class="grabber" aria-hidden="true" />
        <div class="sheet-head">
          <div class="grow">
            <h2 id="sheet-title">
              {editingUser
                ? `编辑「${editingUser.display_name || editingUser.login}」`
                : "新增版本管理员"}
            </h2>
            <p class="muted t13" id="sheet-sub">
              {editingUser
                ? `登录名 ${editingUser.login}（不可修改）。`
                : "一人一账号：填写姓名、登录名、初始密码与角色。"}
            </p>
          </div>
          <button
            type="button"
            class="btn btn-ghost btn-sm btn-icon"
            id="sheet-close"
            aria-label="关闭"
            onClick={closeSheet}
          >
            <Icon name="close" />
          </button>
        </div>
        <form onSubmit={submitSheet}>
          <div class="sheet-body">
            <div class="form-grid">
              <label class="lf">
                姓名
                <span class="note">必填，显示在封版记录、上传人、审计里</span>
                <span class="field">
                  <input
                    id="f-name"
                    ref={nameInputRef}
                    class="sans"
                    value={fName}
                    autoComplete="off"
                    maxLength={32}
                    onInput={(e) => setFName((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
                {dupNameWarn && (
                  <span class="msg warn" id="f-name-warn">
                    已有账号也叫这个名字，操作记录里会不好区分（可以照常保存）。
                  </span>
                )}
              </label>

              <label class="lf">
                登录名
                <span class="note" id="f-login-note">
                  {editingUser ? "创建后不能修改" : "字母、数字、点、下划线、短横线"}
                </span>
                <span
                  class={"field" + (editingUser ? " is-readonly" : "")}
                  id="f-login-field"
                >
                  <input
                    id="f-login"
                    class="sans"
                    value={fLogin}
                    disabled={Boolean(editingUser)}
                    autoComplete="off"
                    spellcheck={false}
                    maxLength={32}
                    onInput={(e) => setFLogin((e.currentTarget as HTMLInputElement).value)}
                  />
                </span>
              </label>

              {!editingUser && (
                <label class="lf" id="f-pass-wrap">
                  初始密码
                  <span class="note">至少 12 位，首次登录后请本人修改</span>
                  <span class="field">
                    <input
                      id="f-pass"
                      type="password"
                      class="sans"
                      value={fPass}
                      autoComplete="new-password"
                      onInput={(e) => setFPass((e.currentTarget as HTMLInputElement).value)}
                    />
                  </span>
                </label>
              )}

              <div class="lf">
                <span>角色</span>
                <span class="seg" id="f-role" role="radiogroup" aria-label="角色">
                  <label>
                    <input
                      type="radio"
                      name="f-role"
                      value="manager"
                      checked={fRole === "manager"}
                      disabled={sheetIsLastAdmin}
                      onChange={() => setFRole("manager")}
                    />
                    版本管理员
                  </label>
                  <label>
                    <input
                      type="radio"
                      name="f-role"
                      value="admin"
                      checked={fRole === "admin"}
                      onChange={() => setFRole("admin")}
                    />
                    系统管理员
                  </label>
                </span>
                <span class="note" id="f-role-note">
                  {sheetIsLastAdmin
                    ? LAST_ADMIN_REASON
                    : "系统管理员还能管理账号、修改 JFrog 仓库路径和存储上限。"}
                </span>
              </div>
            </div>
            {sheetErr && (
              <p class="msg err" id="sheet-msg" role="alert">
                {sheetErr}
              </p>
            )}
          </div>
          <div class="sheet-foot">
            <span class="grow muted t13" />
            <button type="button" class="btn" id="sheet-cancel" disabled={sheetBusy} onClick={closeSheet}>
              取消
            </button>
            <button type="submit" class="btn btn-primary" id="sheet-save" disabled={sheetBusy}>
              {sheetBusy ? "保存中…" : "保存"}
            </button>
          </div>
        </form>
      </section>

      {/* Action Confirmation / Input Modal */}
      {modal && (
        <div
          class="adm-modal-backdrop"
          role="presentation"
          onClick={(e) => {
            if (e.target === e.currentTarget) closeModal();
          }}
        >
          <section
            class="adm-modal glass glass-strong"
            role="dialog"
            aria-modal="true"
            aria-labelledby="adm-modal-title"
          >
            <div class="adm-modal-head">
              <h2 id="adm-modal-title">
                {modal.kind === "reset" && "重置密码"}
                {modal.kind === "toggle-disabled" &&
                  `${modal.disable ? "禁用" : "启用"}账号「${modal.user.display_name || modal.user.login}」？`}
                {modal.kind === "delete-user" &&
                  `删除账号「${modal.user.display_name || modal.user.login}」？`}
                {modal.kind === "revoke-token" && `吊销 API 令牌「${modal.token.name}」？`}
              </h2>
              <button
                type="button"
                class="btn btn-ghost btn-sm btn-icon"
                aria-label="关闭"
                onClick={closeModal}
              >
                <Icon name="close" />
              </button>
            </div>
            <form onSubmit={submitModal}>
              <div class="adm-modal-body">
                {modal.kind === "reset" && (
                  <>
                    <label class="lf">
                      给「{modal.user.display_name || modal.user.login}」设置新密码
                      <span class="field">
                        <input
                          id="rp-new"
                          ref={resetInputRef}
                          type="password"
                          class="sans"
                          value={resetPw}
                          autoComplete="new-password"
                          onInput={(e) => setResetPw((e.currentTarget as HTMLInputElement).value)}
                        />
                      </span>
                      <span class="note">
                        {resetPw.length < 12
                          ? `至少 12 位（当前 ${resetPw.length} / 12）`
                          : `长度已满足（${resetPw.length} 位）`}
                      </span>
                    </label>
                    <p class="msg info">重置后该账号的全部登录立即失效。</p>
                  </>
                )}

                {modal.kind === "toggle-disabled" && (
                  <ul class="adm-cons">
                    {modal.disable ? (
                      <li>禁用后该账号立即不能登录，正在登录的会话也会失效。</li>
                    ) : (
                      <li>启用后该账号可以重新登录。</li>
                    )}
                  </ul>
                )}

                {modal.kind === "delete-user" && (
                  <>
                    <ul class="adm-cons">
                      <li>删除后该登录名不能再被注册使用（防顶替），其全部登录立即失效。</li>
                      <li>操作记录里的历史署名保留不变。</li>
                    </ul>
                    <div class="adm-confirm-copy">
                      <span class="muted t13">请输入以下登录名以确认删除：</span>
                      <div class="adm-confirm-code-row">
                        <code class="mono">{modal.user.login}</code>
                        <button
                          type="button"
                          class="btn btn-sm btn-ghost"
                          onClick={() => {
                            void copyText(modal.user.login).then((ok) => {
                              if (ok) setCopiedLogin(true);
                            });
                          }}
                        >
                          <Icon name={copiedLogin ? "check" : "copy"} />
                          {copiedLogin ? "已复制" : "复制"}
                        </button>
                      </div>
                    </div>
                    <label class="lf">
                      确认登录名
                      <span class={"field" + (deleteMismatch ? " is-invalid" : "")}>
                        <input
                          id="del-confirm-login"
                          ref={deleteInputRef}
                          class="sans"
                          value={deleteTyped}
                          autoComplete="off"
                          spellcheck={false}
                          placeholder={modal.user.login}
                          onInput={(e) => setDeleteTyped((e.currentTarget as HTMLInputElement).value)}
                        />
                      </span>
                      {deleteMismatch && (
                        <span class="msg err">输入与「{modal.user.login}」不一致。</span>
                      )}
                    </label>
                  </>
                )}

                {modal.kind === "revoke-token" && (
                  <ul class="adm-cons">
                    <li>吊销后使用该令牌的 CI/CD 脚本将立即收到 401 拒绝，且不可恢复。</li>
                  </ul>
                )}

                {modalErr && (
                  <p class="msg err" role="alert">
                    {modalErr}
                  </p>
                )}
              </div>
              <div class="adm-modal-foot">
                <button type="button" class="btn" disabled={modalBusy} onClick={closeModal}>
                  取消
                </button>
                <button
                  type="submit"
                  class={
                    "btn " +
                    (modal.kind === "delete-user" ||
                    modal.kind === "revoke-token" ||
                    (modal.kind === "toggle-disabled" && modal.disable)
                      ? "btn-danger"
                      : "btn-primary")
                  }
                  disabled={
                    modalBusy ||
                    (modal.kind === "reset" && resetPw.length < 12) ||
                    (modal.kind === "delete-user" && deleteTyped.trim() !== modal.user.login)
                  }
                >
                  {modalBusy
                    ? "处理中…"
                    : modal.kind === "reset"
                      ? "重置密码"
                      : modal.kind === "toggle-disabled"
                        ? modal.disable
                          ? "禁用"
                          : "启用"
                        : modal.kind === "delete-user"
                          ? "删除账号"
                          : "吊销令牌"}
                </button>
              </div>
            </form>
          </section>
        </div>
      )}
    </div>
  );
}

const mount = document.getElementById("admin-app");
if (mount) {
  const csrf = (window as unknown as { __VR__?: { csrf?: string } }).__VR__?.csrf || "";
  mount.textContent = "";
  render(<AdminApp csrf={csrf} />, mount);
}
