// Uploads one file. Nothing here touches the page: the caller shows
// progress and decides about replacing, retrying and cancelling.
//
//   const t = createTransfer({ file, target, csrf, spaceSession, onProgress });
//   try { const r = await t.start(); }
//   catch (e) { if (errorCode(e) === "target_exists") … await t.start({ overwrite: true }); }
//
// Compared with the old upload.js:
//   - the file is not read completely before the first byte is sent:
//     each chunk is read and hashed in the background while the one
//     before it is on the wire, and the server checks each on arrival;
//   - parts of a package that an earlier build on the server already
//     contains are not sent (the server says which; every chunk is
//     verified as a whole);
//   - start() after any failure continues where it stopped; when only
//     the last step was missing, it does just that step.
import { ApiError, errorCode, liveCSRF, postJSON } from "../api.ts";
import type { ChunkData, KnownMember } from "./chunk.ts";
import { runChunk } from "./pool.ts";
import { sha256js } from "./sha256.ts";
import { listZip } from "./zip.ts";

export type TransferPhase =
  /** Opening the session, comparing with what the server has. */
  | "preparing"
  /** Sending. */
  | "sending"
  /** All bytes are there; the server checks and places the file. */
  | "finishing";

export type TransferProgress = {
  phase: TransferPhase;
  /** Bytes of the file that are safely on the server. */
  done: number;
  total: number;
  /** Bytes that really went over the network. */
  sent: number;
  /** Bytes taken from earlier builds instead of being sent. */
  reused: number;
};

export type TransferOptions = {
  file: File;
  /** Path of the file on the site, e.g. "P/B/正式版本/V1/app.war". */
  target: string;
  csrf: string;
  /** Reservation from /api/space/reserve that lists this file. */
  spaceSession?: string;
  /**
   * Continue this unfinished session (/api/upload/unfinished) with a
   * file the user picked again. Rejects with code "different_file" when
   * it is not the file the session was started with.
   */
  uploadId?: string;
  onProgress?: (p: TransferProgress) => void;
  /** The session's id, as soon as it is known. */
  onSession?: (uploadId: string) => void;
};

export type TransferResult = {
  landed: string;
  replaced?: boolean;
  trash_session?: string;
};

export type Transfer = {
  /**
   * Uploads and places the file. May be called again after it rejected;
   * what is on the server stays there. Rejects with ApiError; codes the
   * caller handles: "target_exists" (ask, then start({overwrite:true})),
   * "session_not_found" (the reservation expired: reserve again and
   * start({spaceSession})), "aborted" (cancel() was called),
   * "different_file", "old_session" (started by the previous version of
   * the site: abandon it and upload anew), "file_unreadable".
   * Short network failures are retried here first.
   */
  start(opts?: { overwrite?: boolean; spaceSession?: string }): Promise<TransferResult>;
  /** Stops after the chunk being sent; the reservation is kept alive. */
  pause(): void;
  resume(): void;
  readonly paused: boolean;
  /** Stops and discards what was sent. */
  cancel(): Promise<void>;
};

type Meta = {
  upload_id: string;
  size: number;
  chunk_size: number;
  total_chunks: number;
  bitmap: string;
  parts?: boolean;
  sums?: string;
  reuse?: boolean;
};

const AHEAD = 2; // chunks prepared while one is on the wire
const REUSE_MIN_FILE = 1024 * 1024;
const REUSE_MIN_SHARE = 0.1;
const RETRY_MS = [500, 1000, 2000, 4000, 8000];
const TOUCH_MS = 60_000;

export function createTransfer(o: TransferOptions): Transfer {
  const { file } = o;
  let spaceSession = o.spaceSession;
  let resumeId = o.uploadId ?? "";
  let uploadId = resumeId;
  // Everything is on the server and complete got no clear answer: the
  // list digest to ask again with. The file may already be in place.
  let unanswered = "";
  let known: KnownMember[] = [];
  let running: Promise<TransferResult> | null = null;
  let cancelled = false;
  let xhr: XMLHttpRequest | null = null;
  let wake: (() => void) | null = null; // set while paused
  let unpaused: Promise<void> = Promise.resolve();
  let stopWait: (() => void) | null = null;
  const sums: string[] = []; // this file's chunk digests
  const prog: TransferProgress = { phase: "preparing", done: 0, total: file.size, sent: 0, reused: 0 };

  const report = (): void => o.onProgress?.({ ...prog });
  const check = (): void => {
    if (cancelled) throw new ApiError("已取消上传", 0, "aborted");
  };

  async function open(): Promise<Meta> {
    let meta: Meta;
    if (resumeId) {
      meta = await postJSON<Meta>("/api/upload/status", o.csrf, { upload_id: resumeId });
      if (!meta.parts) throw new ApiError("这个未传完的文件是旧版本页面留下的，请放弃后重新上传", 0, "old_session", meta);
      if (meta.size !== file.size) throw differentFile();
    } else {
      meta = await postJSON<Meta>("/api/upload/init", o.csrf, {
        target: o.target, size: file.size, parts: true, modified: file.lastModified, space_session: spaceSession ?? "",
      });
    }
    uploadId = meta.upload_id;
    o.onSession?.(uploadId);
    return meta;
  }

  // Asks the server which members of the package it already has.
  // Failing to find out only means that everything is sent.
  async function lookUp(meta: Meta): Promise<void> {
    known = [];
    if (!meta.reuse || file.size < REUSE_MIN_FILE || !meta.bitmap.includes("0")) return;
    try {
      const members = await listZip(file);
      if (!members?.length) return;
      const body = new DataView(new ArrayBuffer(12 * members.length));
      members.forEach((m, i) => {
        body.setUint32(12 * i, m.crc, true);
        body.setUint32(12 * i + 4, m.csize, true);
        body.setUint32(12 * i + 8, m.usize, true);
      });
      const r = await send("/api/upload/known?id=" + encodeURIComponent(meta.upload_id), new Blob([body.buffer]), {}) as { have?: string };
      const bits = atob(r.have ?? "");
      let bytes = 0;
      const found: KnownMember[] = [];
      members.forEach((m, i) => {
        if (((bits.charCodeAt(i >> 3) || 0) >> (i & 7)) & 1) {
          found.push({ key: i, header: m.header, csize: m.csize });
          bytes += m.csize;
        }
      });
      if (bytes < file.size * REUSE_MIN_SHARE) return;
      known = found.sort((a, b) => a.header - b.header);
    } catch (e) {
      check();
      if (e instanceof ApiError && e.status === 401) throw e;
    }
  }

  // The known members whose bytes may lie in [start, end). A local
  // header is at most 30 + 2 × 65535 bytes long.
  function knownIn(start: number, end: number): KnownMember[] {
    const out: KnownMember[] = [];
    let lo = 0;
    let hi = known.length;
    while (lo < hi) { // members before the chunk can only reach in one at a time
      const mid = (lo + hi) >> 1;
      if ((known[mid] as KnownMember).header < start) lo = mid + 1;
      else hi = mid;
    }
    for (let i = Math.max(0, lo - 1); i < known.length; i++) {
      const m = known[i] as KnownMember;
      if (m.header >= end) break;
      if (m.header + 30 + 131070 + m.csize > start) out.push(m);
    }
    return out;
  }

  function send(url: string, body: Blob, headers: Record<string, string>, onSent?: (n: number) => void): Promise<unknown> {
    return new Promise((resolve, reject) => {
      const x = new XMLHttpRequest();
      xhr = x;
      x.open("POST", url);
      x.setRequestHeader("X-CSRF-Token", liveCSRF(o.csrf));
      x.setRequestHeader("Content-Type", "application/octet-stream");
      for (const k in headers) x.setRequestHeader(k, headers[k] as string);
      if (onSent) x.upload.onprogress = (e) => onSent(e.loaded);
      x.onerror = () => reject(new ApiError("网络中断，上传失败", 0, "network"));
      x.onabort = () => reject(new ApiError("已取消上传", 0, "aborted"));
      x.onload = () => {
        const b = parse(x.responseText);
        if (x.status === 200 && b) resolve(b);
        else reject(new ApiError(b?.error || "上传失败（HTTP " + x.status + "）", x.status, b?.code || (x.status === 200 ? "bad_response" : ""), b));
      };
      x.send(body);
    }).finally(() => { xhr = null; });
  }

  async function sleep(ms: number): Promise<void> {
    await new Promise<void>((r) => { const t = setTimeout(r, ms); stopWait = () => { clearTimeout(t); r(); }; });
    stopWait = null;
  }

  // The server answers a repeated request for a file it has placed like
  // the first one, so asking again is always safe.
  async function complete(list: string, overwrite: boolean): Promise<TransferResult> {
    for (let attempt = 0; ; attempt++) {
      check();
      try {
        const r = await postJSON<TransferResult>("/api/upload/complete", o.csrf, { upload_id: uploadId, overwrite, list_sha256: list });
        unanswered = "";
        return r;
      } catch (e) {
        if (!passing(e)) {
          if ((e as ApiError).status !== 401) unanswered = ""; // 401: log in, then ask again
          throw e;
        }
        unanswered = list;
        const wait = RETRY_MS[attempt];
        if (wait === undefined) throw e instanceof ApiError ? e : new ApiError("网络中断，上传失败", 0, "network");
        await sleep(wait);
      }
    }
  }

  async function sendChunk(i: number, start: number, end: number, first: ChunkData): Promise<void> {
    let c = first;
    const base = prog.done;
    for (let attempt = 0; ; attempt++) {
      check();
      try {
        const url = "/api/upload/chunk?id=" + encodeURIComponent(uploadId) + "&index=" + i + (c.refs ? "&refs=" + c.refs : "");
        const body = c.body ?? file.slice(start, end);
        const n = body.size;
        await send(url, body, { "X-Chunk-SHA256": c.sum }, (loaded) => {
          prog.done = base + Math.floor((end - start) * 0.99 * Math.min(1, loaded / Math.max(1, n)));
          report();
        });
        prog.sent += n;
        if (c.refs) prog.reused += Math.max(0, end - start - n);
        prog.done = base + end - start;
        report();
        return;
      } catch (e) {
        prog.done = base;
        check();
        const err = e as ApiError;
        if (c.refs && err.status >= 400 && err.status !== 401 && err.code !== "session_not_found") {
          // The earlier build changed or is gone: send everything.
          known = [];
          c = await prepare(start, end);
          continue;
        }
        const wait = RETRY_MS[attempt];
        if (!passing(err) && err.code !== "chunk_mismatch" || wait === undefined) throw e;
        await sleep(wait);
        // Damaged on the way, or the file changed after it was hashed.
        if (err.code === "chunk_mismatch") c = await prepare(start, end);
      }
    }
  }

  async function prepare(start: number, end: number, withKnown = true): Promise<ChunkData> {
    try {
      return await runChunk({ file, start, end, known: withKnown ? knownIn(start, end) : [] });
    } catch (e) {
      throw new ApiError("读取本地文件失败，文件可能已被改动或移走：" + (e instanceof Error ? e.message : String(e)), 0, "file_unreadable");
    }
  }

  // Goes through the file once and sends what the server lacks.
  async function pass(meta: Meta): Promise<void> {
    prog.done = 0;
    const have = (i: number): string => (meta.bitmap[i] === "1" && meta.sums ? meta.sums.slice(64 * i, 64 * i + 64) : "");
    const ready = new Map<number, Promise<ChunkData>>();
    const cs = meta.chunk_size;
    for (let i = 0; i < meta.total_chunks; i++) {
      await unpaused;
      check();
      for (let j = i; j <= Math.min(i + AHEAD, meta.total_chunks - 1); j++) {
        if (ready.has(j) || (have(j) && have(j) === sums[j])) continue;
        const p = prepare(j * cs, Math.min((j + 1) * cs, file.size), !have(j));
        p.catch(() => undefined); // reported when its turn comes
        ready.set(j, p);
      }
      const start = i * cs;
      const end = Math.min(start + cs, file.size);
      const p = ready.get(i);
      if (p) {
        const c = await p;
        ready.delete(i);
        check();
        sums[i] = c.sum;
        if (have(i) !== c.sum) {
          if (have(i) && resumeId) throw differentFile();
          await sendChunk(i, start, end, c);
          continue;
        }
      }
      prog.done += end - start;
      report();
    }
  }

  async function run(overwrite: boolean): Promise<TransferResult> {
    prog.phase = "preparing";
    prog.sent = prog.reused = 0;
    report();
    // Chunks keep the reservation alive; a pause or a slow server may
    // not send any for a long time.
    const touch = setInterval(() => {
      if (spaceSession) postJSON("/api/space/reserve/touch", o.csrf, { session_id: spaceSession }).catch(() => undefined);
    }, TOUCH_MS);
    try {
      if (unanswered) {
        prog.phase = "finishing";
        prog.done = file.size;
        report();
        try {
          return await complete(unanswered, overwrite);
        } catch (e) {
          const code = errorCode(e);
          if (code === "session_not_found") resumeId = ""; // really gone: from the start
          else if (code !== "hash_mismatch" && code !== "conflict") throw e;
          prog.phase = "preparing";
          prog.done = 0;
          report();
        }
      }
      let meta = await open();
      check();
      await lookUp(meta);
      for (let round = 0; ; round++) {
        prog.phase = "sending";
        await pass(meta);
        check();
        prog.phase = "finishing";
        report();
        try {
          return await complete(listDigest(sums.slice(0, meta.total_chunks)), overwrite);
        } catch (e) {
          // The server found chunks that are not (or no longer) right:
          // compare again and send just those.
          const code = errorCode(e);
          if (round >= 2 || code !== "hash_mismatch" && code !== "conflict") throw e;
          const again = await postJSON<Meta>("/api/upload/status", o.csrf, { upload_id: uploadId });
          if (code === "conflict" && !again.bitmap.includes("0")) throw e; // placing failed, not the content
          meta = again;
        }
      }
    } finally {
      clearInterval(touch);
    }
  }

  return {
    start(opts = {}) {
      if (running) return running;
      if (opts.spaceSession !== undefined) spaceSession = opts.spaceSession;
      cancelled = false;
      running = run(Boolean(opts.overwrite)).finally(() => { running = null; });
      return running;
    },
    pause() {
      if (!wake) unpaused = new Promise((r) => { wake = r; });
    },
    resume() {
      wake?.();
      wake = null;
    },
    get paused() { return wake !== null; },
    async cancel() {
      cancelled = true;
      xhr?.abort();
      stopWait?.();
      wake?.();
      wake = null;
      await running?.catch(() => undefined);
      if (uploadId) await postJSON("/api/upload/abort", o.csrf, { upload_id: uploadId }).catch(() => undefined);
      uploadId = unanswered = "";
    },
  };
}

/** Worth asking again: no answer, or the server had a passing problem. */
function passing(e: unknown): boolean {
  if (!(e instanceof ApiError)) return true; // fetch without a connection
  return e.code === "network" || e.status >= 500 && e.status !== 507;
}

function differentFile(): ApiError {
  return new ApiError("选的不是原来那个文件，不能续传", 0, "different_file");
}

function parse(text: string): { error?: string; code?: string } | null {
  try {
    return JSON.parse(text) as { error?: string; code?: string };
  } catch {
    return null; // a proxy page, an empty body
  }
}

/** SHA-256 over the raw chunk digests in order. */
function listDigest(sums: string[]): string {
  const raw = new Uint8Array(32 * sums.length);
  sums.forEach((s, i) => {
    for (let j = 0; j < 32; j++) raw[32 * i + j] = parseInt(s.slice(2 * j, 2 * j + 2), 16);
  });
  return sha256js(raw);
}
