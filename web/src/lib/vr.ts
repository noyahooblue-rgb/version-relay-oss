// Typed access to the shared page chrome in web/static/app.js
// (window.VRC): toasts and the three-grade confirm dialog. The new
// pages reuse them so every page looks and behaves the same.

export type ToastOptions = {
  error?: boolean;
  icon?: string;
  tone?: string;
  ms?: number;
  undo?: () => void;
};

export type ConfirmOptions = {
  level: 1 | 2 | 3;
  title: string;
  lead?: string;
  cons?: string[];
  bodyHtml?: string;
  confirmText?: string;
  danger?: boolean;
  requireText?: string;
  returnFocus?: HTMLElement | null;
  onOpen?: (modal: HTMLElement, okBtn: HTMLButtonElement | null) => void;
  onConfirm?: (modal: HTMLElement) => unknown;
};

export type SealInfo = { tone: string; text: string; icon: string; tip: string };

type VRC = {
  sealInfo?: (state: string, mode?: string) => SealInfo;
  toast?: (text: string, opts?: ToastOptions) => (() => void) | undefined;
  confirm?: (opts: ConfirmOptions) => Promise<unknown>;
};

function vrc(): VRC {
  return ((window as unknown as { VRC?: VRC }).VRC) ?? {};
}

/** Shows a toast; returns its dismiss function (a no-op without app.js). */
export function toast(text: string, opts: ToastOptions = {}): () => void {
  const t = vrc().toast;
  return (t && t(text, opts)) || (() => {});
}

/** Asks for confirmation via shared VRC.confirm (role=alertdialog, focus trap, G-2 Enter guard). */
export async function confirmAsk(opts: ConfirmOptions): Promise<boolean> {
  const c = vrc().confirm;
  if (!c) return false;
  return Boolean(await c(opts));
}

/** Runs shared VRC.confirm and returns its resolved payload (or false on cancel). */
export async function confirmValue<T = boolean>(opts: ConfirmOptions): Promise<T | false> {
  const c = vrc().confirm;
  if (!c) return false;
  const v = await c(opts);
  return v ? (v as T) : false;
}

/** Words and tone for a type layer's seal state; mode is the open unseal window. */
export function sealInfo(state: string, mode?: string): SealInfo {
  return vrc().sealInfo?.(state, mode) ?? { tone: "idle", text: state, icon: "", tip: "" };
}
