import { test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { deflateRawSync, crc32 } from "node:zlib";
import { createSHA256 } from "hash-wasm";
import { sha256js } from "./sha256.ts";
import { listZip } from "./zip.ts";
import { prepareChunk, type KnownMember } from "./chunk.ts";

const nodeSum = (d: Uint8Array): string => createHash("sha256").update(d).digest("hex");

function noise(seed: number, n: number): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(n);
  let x = seed * 2654435761 + 1;
  for (let i = 0; i < n; i++) {
    x ^= x << 13; x ^= x >>> 17; x ^= x << 5;
    out[i] = x;
  }
  return out;
}

test("both hashers agree with Node for every padding length", async () => {
  const wasm = await createSHA256();
  for (const n of [0, 1, 55, 56, 57, 63, 64, 65, 119, 120, 128, 1000, 100_003]) {
    const d = noise(n + 1, n);
    assert.equal(sha256js(d), nodeSum(d), "js " + n);
    assert.equal(wasm.init().update(d).digest("hex"), nodeSum(d), "wasm " + n);
  }
});

type Entry = { name: string; data: Uint8Array; store?: boolean };

function zip(entries: Entry[], comment = ""): Buffer {
  const parts: Buffer[] = [];
  const cd: Buffer[] = [];
  let off = 0;
  for (const e of entries) {
    const name = Buffer.from(e.name);
    const body = e.store ? Buffer.from(e.data) : deflateRawSync(e.data);
    const h = Buffer.alloc(30);
    h.writeUInt32LE(0x04034b50, 0);
    h.writeUInt16LE(e.store ? 0 : 8, 8);
    h.writeUInt16LE(name.length, 26);
    h.writeUInt16LE(4, 28); // extra field only in the local header
    const c = Buffer.alloc(46);
    c.writeUInt32LE(0x02014b50, 0);
    c.writeUInt16LE(e.store ? 0 : 8, 10);
    c.writeUInt32LE(crc32(e.data), 16);
    c.writeUInt32LE(body.length, 20);
    c.writeUInt32LE(e.data.length, 24);
    c.writeUInt16LE(name.length, 28);
    c.writeUInt32LE(off, 42);
    parts.push(h, name, Buffer.alloc(4), body);
    cd.push(c, name);
    off += 34 + name.length + body.length;
  }
  const dir = Buffer.concat(cd);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(entries.length, 8);
  end.writeUInt16LE(entries.length, 10);
  end.writeUInt32LE(dir.length, 12);
  end.writeUInt32LE(off, 16);
  end.writeUInt16LE(comment.length, 20);
  return Buffer.concat([...parts, dir, end, Buffer.from(comment)]);
}

function sample(comment = ""): Buffer {
  const inner = zip([{ name: "I.class", data: noise(9, 4000) }, { name: "tiny", data: noise(8, 20) }]);
  return zip([
    { name: "A.class", data: noise(1, 5000) },
    { name: "lib/inner.jar", data: inner, store: true },
    { name: "B.class", data: noise(2, 7000) },
  ], comment);
}

test("members are found, nested stored packages are opened", async () => {
  for (const comment of ["", "built by hand"]) {
    const ms = await listZip(new Blob([new Uint8Array(sample(comment))]));
    assert.deepEqual(ms?.map((m) => m.usize), [5000, 4000, 7000]);
  }
  assert.equal(await listZip(new Blob([noise(3, 5000)])), null);
  assert.equal(await listZip(new Blob([])), null);
});

test("a chunk body plus the referenced bytes is the chunk again", async () => {
  const raw = new Uint8Array(sample());
  const file = new Blob([raw]);
  const ms = (await listZip(file)) ?? [];
  const known: KnownMember[] = ms.map((m, i) => ({ key: i, header: m.header, csize: m.csize }));
  for (const size of [raw.length, 3000, 777]) {
    let sent = 0;
    for (let s = 0; s < raw.length; s += size) {
      const end = Math.min(s + size, raw.length);
      const c = await prepareChunk({ file, start: s, end, known }, sha256js);
      const want = raw.subarray(s, end);
      assert.equal(c.sum, nodeSum(want));
      const body = c.body ? await c.body.arrayBuffer() : want.slice().buffer;
      const v = new DataView(body);
      const lit = new Uint8Array(body, c.refs * 16);
      const got = new Uint8Array(end - s);
      let at = 0, l = 0;
      for (let r = 0; r < c.refs; r++) {
        const f = (k: number): number => v.getUint32(16 * r + 4 * k, true);
        const m = known[f(1)] as KnownMember;
        const dv = new DataView(raw.buffer, m.header);
        const from = m.header + 30 + dv.getUint16(26, true) + dv.getUint16(28, true) + f(2);
        got.set(lit.subarray(l, l + f(0) - at), at);
        l += f(0) - at;
        got.set(raw.subarray(from, from + f(3)), f(0));
        at = f(0) + f(3);
      }
      got.set(lit.subarray(l), at);
      assert.deepEqual(got, want);
      sent += body.byteLength;
    }
    if (size === raw.length) assert.ok(sent < 800, "sent " + sent);
  }
});
