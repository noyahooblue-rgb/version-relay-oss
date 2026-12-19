// IPv4 address / CIDR parsing for the developer-subnet list (moved from
// settings-access.js, redesign v2 batch 7). Pure: unit-tested in
// cidr.test.ts.

export type CIDRInfo =
  | { valid: true; canonical: string; startIP: string; endIP: string; count: number; prefix: number }
  | { valid: false; empty?: true; error?: string; canonical?: string; startIP?: string; endIP?: string; count?: number };

/** The widest subnet the list accepts. */
export const MIN_PREFIX = 16;

function fmt(v: number): string {
  return [(v >>> 24) & 255, (v >>> 16) & 255, (v >>> 8) & 255, v & 255].join(".");
}

export function parseIPv4CIDR(raw: string): CIDRInfo {
  const s = (raw || "").trim();
  if (!s) return { valid: false, empty: true };
  const parts = s.split("/");
  if (parts.length > 2) return { valid: false, error: "格式不正确，请输入 IPv4 地址或 CIDR（如 203.0.113.0/24）" };
  const octets = (parts[0] ?? "").split(".");
  if (octets.length !== 4) return { valid: false, error: "仅支持 IPv4 地址或网段" };
  let ipNum = 0;
  for (const o of octets) {
    if (!/^\d+$/.test(o)) return { valid: false, error: "IPv4 地址段必须为数字" };
    const n = parseInt(o, 10);
    if (n < 0 || n > 255) return { valid: false, error: "IPv4 地址段必须在 0–255 之间" };
    ipNum = ((ipNum << 8) | n) >>> 0;
  }
  let prefix = 32;
  if (parts.length === 2) {
    const p = parts[1] ?? "";
    if (!/^\d+$/.test(p)) return { valid: false, error: "前缀长度必须为数字" };
    prefix = parseInt(p, 10);
    if (prefix < 0 || prefix > 32) return { valid: false, error: "IPv4 前缀长度必须在 0–32 之间" };
  }
  const mask = prefix === 0 ? 0 : (0xffffffff << (32 - prefix)) >>> 0;
  const start = (ipNum & mask) >>> 0;
  const end = (start | (~mask >>> 0)) >>> 0;
  const count = end - start + 1;
  const startIP = fmt(start);
  const endIP = fmt(end);
  const canonical = startIP + "/" + prefix;
  if (prefix < MIN_PREFIX) {
    return {
      valid: false, canonical, startIP, endIP, count,
      error: "网段范围过宽（/" + prefix + " 覆盖 " + count.toLocaleString() + " 个地址），最宽只允许 /16（65,536 个地址）",
    };
  }
  return { valid: true, canonical, startIP, endIP, count, prefix };
}
