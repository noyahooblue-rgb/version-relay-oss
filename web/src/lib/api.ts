// Redesign v2 batch 6: the typed API layer every new page uses.
// Errors keep the server's machine code (409 exists, delete_blocked…)
// so callers branch on it instead of on message text.
//
// The API contract gate (internal/web/api_contract_gate_test.go) reads
// every "/api/..." literal in web/src too: a literal on a line that
// calls getJSON( is a GET, every other one a POST.

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(message: string, status: number, code: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

type ErrorBody = { error?: string; code?: string };

async function decode<T>(r: Response, fallback: string): Promise<T> {
  let body: unknown = null;
  let parsed = false;
  try {
    body = await r.json();
    parsed = true;
  } catch {
    // A non-JSON answer (proxy page, empty body) still has a status.
  }
  if (!r.ok) {
    const e = (body ?? {}) as ErrorBody;
    throw new ApiError(e.error || fallback + "（HTTP " + r.status + "）", r.status, e.code || "");
  }
  if (!parsed && r.status !== 204) {
    // A 200 that is not JSON (a login page, a proxy notice) is an
    // error, never an empty result (review ax78jgvb P2-3).
    throw new ApiError(fallback + "：服务器返回的不是预期的数据（HTTP " + r.status + "），请刷新页面后重试", r.status, "bad_response");
  }
  return body as T;
}

/** The session ended (401): the page should send the user to log in. */
export function isAuthError(e: unknown): boolean {
  return e instanceof ApiError && e.status === 401;
}

/**
 * The CSRF token to send: app.js keeps the live one in window.VRC.csrf
 * (VR.setCSRF rotates it after a password change); the page's own
 * token is the fallback when app.js is absent (review wkfecrs8 P2-2).
 */
export function liveCSRF(pageToken: string): string {
  const w = (globalThis as { window?: { VRC?: { csrf?: unknown } } }).window;
  const t = w?.VRC?.csrf;
  return typeof t === "string" && t ? t : pageToken;
}

export async function getJSON<T>(url: string): Promise<T> {
  const r = await fetch(url, { method: "GET", credentials: "same-origin" });
  return decode<T>(r, "加载失败");
}

export async function postJSON<T>(url: string, csrf: string, body: unknown = {}): Promise<T> {
  const r = await fetch(url, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": liveCSRF(csrf) },
    body: JSON.stringify(body),
  });
  return decode<T>(r, "操作失败");
}

export async function postForm<T>(url: string, csrf: string, form: FormData): Promise<T> {
  const r = await fetch(url, {
    method: "POST",
    credentials: "same-origin",
    headers: { "X-CSRF-Token": liveCSRF(csrf) },
    body: form,
  });
  return decode<T>(r, "上传失败");
}

export function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

export function errorCode(e: unknown): string {
  return e instanceof ApiError ? e.code : "";
}
