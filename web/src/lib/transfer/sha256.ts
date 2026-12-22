// SHA-256 of one buffer in plain JavaScript. Only used where neither
// crypto.subtle (needs HTTPS) nor WebAssembly is available, e.g. when a
// company policy turns WebAssembly off: slower (about 60 MB/s), same
// result.

const K = new Uint32Array(64);
const H0 = new Uint32Array(8);
{
  // Fractional parts of the cube and square roots of the first primes.
  let n = 0;
  for (let p = 2; n < 64; p++) {
    let prime = true;
    for (let d = 2; d * d <= p; d++) if (p % d === 0) { prime = false; break; }
    if (!prime) continue;
    if (n < 8) H0[n] = (Math.sqrt(p) % 1) * 4294967296;
    K[n++] = (Math.cbrt(p) % 1) * 4294967296;
  }
}

export function sha256js(data: Uint8Array): string {
  const h = new Uint32Array(H0);
  const w = new Uint32Array(64);
  const whole = data.length - (data.length % 64);
  blocks(h, w, data, whole);
  const rest = data.length - whole;
  const tail = new Uint8Array(rest < 56 ? 64 : 128);
  tail.set(data.subarray(whole));
  tail[rest] = 0x80;
  const v = new DataView(tail.buffer);
  v.setUint32(tail.length - 8, Math.floor(data.length / 0x20000000));
  v.setUint32(tail.length - 4, (data.length << 3) >>> 0);
  blocks(h, w, tail, tail.length);
  let out = "";
  for (const x of h) out += x.toString(16).padStart(8, "0");
  return out;
}

function blocks(h: Uint32Array, w: Uint32Array, d: Uint8Array, len: number): void {
  const at = (a: Uint32Array | Uint8Array, i: number): number => a[i] as number;
  for (let p = 0; p < len; p += 64) {
    for (let i = 0, j = p; i < 16; i++, j += 4) {
      w[i] = (at(d, j) << 24) | (at(d, j + 1) << 16) | (at(d, j + 2) << 8) | at(d, j + 3);
    }
    for (let i = 16; i < 64; i++) {
      const x = at(w, i - 15), y = at(w, i - 2);
      const s0 = ((x >>> 7) | (x << 25)) ^ ((x >>> 18) | (x << 14)) ^ (x >>> 3);
      const s1 = ((y >>> 17) | (y << 15)) ^ ((y >>> 19) | (y << 13)) ^ (y >>> 10);
      w[i] = (at(w, i - 16) + s0 + at(w, i - 7) + s1) | 0;
    }
    let a = at(h, 0) | 0, b = at(h, 1) | 0, c = at(h, 2) | 0, e4 = at(h, 3) | 0;
    let e = at(h, 4) | 0, f = at(h, 5) | 0, g = at(h, 6) | 0, hh = at(h, 7) | 0;
    for (let i = 0; i < 64; i++) {
      const s1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const t1 = (hh + s1 + ((e & f) ^ (~e & g)) + at(K, i) + at(w, i)) | 0;
      const s0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const t2 = (s0 + ((a & b) ^ (a & c) ^ (b & c))) | 0;
      hh = g; g = f; f = e; e = (e4 + t1) | 0;
      e4 = c; c = b; b = a; a = (t1 + t2) | 0;
    }
    h[0] = at(h, 0) + a; h[1] = at(h, 1) + b; h[2] = at(h, 2) + c; h[3] = at(h, 3) + e4;
    h[4] = at(h, 4) + e; h[5] = at(h, 5) + f; h[6] = at(h, 6) + g; h[7] = at(h, 7) + hh;
  }
}
