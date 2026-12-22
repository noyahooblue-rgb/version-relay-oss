// Prepares one chunk: read it, hash it, and leave out the bytes the
// server already has. Runs in the worker (transfer-worker.js); without
// workers the page runs it itself.
import { dataOffset, headerEnd, MIN_MEMBER } from "./zip.ts";

/** A member the server has: its number in the list sent to the server. */
export type KnownMember = { key: number; header: number; csize: number };

export type ChunkJob = { file: Blob; start: number; end: number; known: KnownMember[] };

/**
 * body = refs references of 16 bytes, then the bytes they do not cover;
 * null when the chunk is sent as it is (then the page sends the file
 * slice itself: Chrome streams it from disk, while an ArrayBuffer body
 * took 390 ms instead of 27 ms per 8 MB).
 */
export type ChunkData = { sum: string; body: Blob | null; refs: number };

export type Hasher = (data: Uint8Array<ArrayBuffer>) => string | Promise<string>;

export async function prepareChunk(job: ChunkJob, hash: Hasher): Promise<ChunkData> {
  const { file, start, end } = job;
  const buf = await file.slice(start, end).arrayBuffer();
  const data = new Uint8Array(buf);
  const sum = await hash(data);
  const dv = new DataView(buf);
  const refs: number[] = [];
  let pos = start;
  let covered = 0;
  for (const m of job.known) {
    const inside = m.header >= start && m.header + 30 <= end;
    const from = inside ? headerEnd(dv, m.header - start, m.header) : await dataOffset(file, m.header);
    if (!from) continue;
    const a = Math.max(from, pos);
    const b = Math.min(from + m.csize, end);
    if (b - a < MIN_MEMBER) continue;
    refs.push(a - start, m.key, a - from, b - a);
    covered += b - a;
    pos = b;
  }
  if (!refs.length) return { sum, body: null, refs: 0 };
  const table = refs.length * 4;
  const body = new Uint8Array(table + data.length - covered);
  const out = new DataView(body.buffer);
  refs.forEach((v, i) => out.setUint32(i * 4, v, true));
  let w = table;
  let r = 0;
  for (let i = 0; i < refs.length; i += 4) {
    const at = refs[i] as number;
    body.set(data.subarray(r, at), w);
    w += at - r;
    r = at + (refs[i + 3] as number);
  }
  body.set(data.subarray(r), w);
  return { sum, body: new Blob([body]), refs: refs.length / 4 };
}
