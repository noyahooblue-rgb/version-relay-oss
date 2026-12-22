// Background thread of the upload: reading and hashing never block the
// page. Bundled as web/static/dist/transfer-worker.js.
import { createSHA256 } from "hash-wasm";
import { prepareChunk, type ChunkJob, type Hasher } from "./chunk.ts";
import { sha256js } from "./sha256.ts";

const hex = (b: ArrayBuffer): string => Array.from(new Uint8Array(b), (x) => x.toString(16).padStart(2, "0")).join("");

// crypto.subtle exists only over HTTPS; the site normally runs on plain
// HTTP, where WebAssembly is the fast way.
async function pickHasher(): Promise<Hasher> {
  const subtle = (globalThis.crypto as Crypto | undefined)?.subtle as SubtleCrypto | undefined;
  if (subtle) return async (d) => hex(await subtle.digest("SHA-256", d));
  try {
    const h = await createSHA256();
    return (d) => h.init().update(d).digest("hex");
  } catch {
    return sha256js;
  }
}
const hasher = pickHasher();

const scope = globalThis as unknown as {
  onmessage: ((e: MessageEvent<ChunkJob>) => void) | null;
  postMessage(msg: unknown): void;
};
scope.onmessage = (e) => {
  hasher
    .then((h) => prepareChunk(e.data, h))
    .then(
      (r) => scope.postMessage(r),
      (err: unknown) => scope.postMessage({ error: err instanceof Error ? err.message : String(err) }),
    );
};
