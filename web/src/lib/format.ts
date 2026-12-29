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

/** A moment in seconds since 1970, in the reader's own time zone: 2027-01-23 09:05. */
export function fmtWhen(sec: number): string {
  const d = new Date(sec * 1000);
  const two = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${two(d.getMonth() + 1)}-${two(d.getDate())} ${two(d.getHours())}:${two(d.getMinutes())}`;
}

/** Where a changed file lies: "own jar › path in it", or its path in the module. */
export function placeOf(jar: string | undefined, rel: string): string {
  if (!jar || jar === rel) return rel;
  const at = rel.lastIndexOf("!/");
  return jar + " › " + (at < 0 ? rel : rel.slice(at + 2));
}
