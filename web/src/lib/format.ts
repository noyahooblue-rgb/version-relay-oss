export function fmtBytes(n: number): string {
  if (n >= 1073741824) return (n / 1073741824).toFixed(2) + " GB";
  if (n >= 1048576) return (n / 1048576).toFixed(2) + " MB";
  if (n >= 1024) return (n / 1024).toFixed(1) + " KB";
  return n + " B";
}

/** Encodes a slash-separated relative path for a URL, keeping the slashes. */
export function encRel(rel: string): string {
  return encodeURIComponent(rel).replace(/%2F/g, "/");
}
