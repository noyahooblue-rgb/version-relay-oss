// Finds the members of a zip-based package (jar, war, zip) from its
// central directory, without reading the contents. The server does the
// same with earlier builds (internal/zipseg): equal keys mean equal
// compressed bytes, almost certainly — every chunk is still checked
// against its SHA-256, so a wrong guess costs a resend, nothing else.

export type ZipMember = {
  crc: number;
  csize: number;
  usize: number;
  /** Offset of the member's local header in the file. */
  header: number;
};

/** Members smaller than this are cheaper to send than to refer to. */
export const MIN_MEMBER = 128;
const MAX_DEPTH = 3;
const MAX_MEMBERS = 400_000;
const MAX_CD = 64 * 1024 * 1024;

async function view(f: Blob, start: number, end: number): Promise<DataView> {
  return new DataView(await f.slice(start, end).arrayBuffer());
}

/** The members of a zip, or null when the file is not one. */
export async function listZip(f: Blob): Promise<ZipMember[] | null> {
  const out: ZipMember[] = [];
  return (await list(f, 0, f.size, 0, out)) ? out : null;
}

async function list(f: Blob, base: number, size: number, depth: number, out: ZipMember[]): Promise<boolean> {
  const dir = await directory(f, base, size);
  if (!dir) return false;
  const { cd } = dir;
  let p = 0;
  for (let n = dir.count; n > 0; n--) {
    if (p + 46 > cd.byteLength || cd.getUint32(p, true) !== 0x02014b50) return false;
    const method = cd.getUint16(p + 10, true);
    const crc = cd.getUint32(p + 16, true);
    const csize = cd.getUint32(p + 20, true);
    const usize = cd.getUint32(p + 24, true);
    const hdr = cd.getUint32(p + 42, true);
    p += 46 + cd.getUint16(p + 28, true) + cd.getUint16(p + 30, true) + cd.getUint16(p + 32, true);
    if (csize < MIN_MEMBER || csize === 0xffffffff || hdr === 0xffffffff || hdr + 30 + csize > size) continue;
    if (method === 0 && depth < MAX_DEPTH) {
      const data = await dataOffset(f, base + hdr);
      if (data > 0 && data + csize <= base + size) {
        const mark = out.length;
        if (await list(f, data, csize, depth + 1, out)) continue;
        out.length = mark;
      }
    }
    if (out.length >= MAX_MEMBERS) return false;
    out.push({ crc, csize, usize, header: base + hdr });
  }
  return true;
}

async function directory(f: Blob, base: number, size: number): Promise<{ cd: DataView; count: number } | null> {
  const tail = Math.min(size, 22 + 65535);
  if (tail < 22) return null;
  // Nearly every file has no comment: try the last 22 bytes first.
  for (const t of [22, tail]) {
    const b = await view(f, base + size - t, base + size);
    for (let i = t - 22; i >= 0; i--) {
      if (b.getUint32(i, true) !== 0x06054b50 || i + 22 + b.getUint16(i + 20, true) !== t) continue;
      const count = b.getUint16(i + 10, true);
      const len = b.getUint32(i + 12, true);
      const off = b.getUint32(i + 16, true);
      // Zip64 and archives with data in front are left alone.
      if (count === 0xffff || off === 0xffffffff || off + len !== size - t + i || len > MAX_CD) return null;
      return { cd: await view(f, base + off, base + off + len), count };
    }
  }
  return null;
}

/** Where a member's bytes start; 0 when there is no local header at off. */
export async function dataOffset(f: Blob, off: number): Promise<number> {
  return headerEnd(await view(f, off, off + 30), 0, off);
}

/** dataOffset for a header already in memory at position p of v. */
export function headerEnd(v: DataView, p: number, off: number): number {
  if (p + 30 > v.byteLength || v.getUint32(p, true) !== 0x04034b50) return 0;
  return off + 30 + v.getUint16(p + 26, true) + v.getUint16(p + 28, true);
}
