// createTransfer against a small stand-in for the server whose network
// can be cut, before or after a request took effect.
import { afterEach, beforeEach, test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { ApiError } from "../api.ts";
import { createTransfer } from "./index.ts";

type Answer = { status: number; body: object };
/** "before": the request never arrives; "after": only its answer is lost. */
type Cut = "before" | "after" | number;

const CHUNK = 1000;
const sum = (d: Uint8Array): string => createHash("sha256").update(d).digest("hex");

class Server {
  log: string[] = [];
  cuts: Record<string, Cut[]> = {};
  landed: Uint8Array | null = null;
  private seq = 0;
  private open: { id: string; size: number; got: (Uint8Array | null)[] } | null = null;
  private finished = new Map<string, Answer>();

  forget(): void { // a restart: the session is gone, so is the memory
    this.open = null;
    this.finished.clear();
  }
  count(what: string): number { return this.log.filter((l) => l === what).length; }

  async handle(url: string, body: Blob): Promise<Answer | null> {
    const u = new URL(url, "http://192.0.2.1");
    const what = u.pathname.split("/").pop() as string;
    this.log.push(what);
    const cut = this.cuts[what]?.shift();
    if (cut === "before") return null;
    if (typeof cut === "number") return { status: cut, body: {} };
    const a = this.answer(what, u.searchParams, new Uint8Array(await body.arrayBuffer()));
    return cut === "after" ? null : a;
  }

  private answer(what: string, q: URLSearchParams, raw: Uint8Array): Answer {
    const req = what === "chunk" ? {} : JSON.parse(new TextDecoder().decode(raw)) as Record<string, unknown>;
    const gone = { status: 404, body: { code: "session_not_found", error: "gone" } };
    if (what === "init") {
      const size = req["size"] as number;
      this.open ??= { id: "s" + ++this.seq, size, got: Array<null>(Math.ceil(size / CHUNK)).fill(null) };
    }
    const done = this.finished.get(String(req["upload_id"]));
    if (what === "complete" && done) return done;
    const o = this.open;
    if (!o || what !== "init" && o.id !== (q.get("id") ?? req["upload_id"])) return gone;
    if (what === "chunk") o.got[Number(q.get("index"))] = raw;
    if (what === "complete") {
      if (this.landed && !req["overwrite"]) return { status: 409, body: { code: "target_exists", error: "exists" } };
      this.landed = new Uint8Array(Buffer.concat(o.got.map((g) => g ?? new Uint8Array())));
      const a = { status: 200, body: { landed: "x" } };
      this.finished.set(o.id, a);
      this.open = null;
      return a;
    }
    return { status: 200, body: {
      upload_id: o.id, size: o.size, chunk_size: CHUNK, total_chunks: o.got.length, parts: true,
      bitmap: o.got.map((g) => (g ? "1" : "0")).join(""),
      sums: o.got.map((g) => (g ? sum(g) : "0".repeat(64))).join(""),
    } };
  }
}

let server: Server;
const saved = { fetch: globalThis.fetch, setTimeout: globalThis.setTimeout };

beforeEach(() => {
  server = new Server();
  const g = globalThis as unknown as Record<string, unknown>;
  g["fetch"] = async (url: string, init: { body: string }) => {
    const a = await server.handle(url, new Blob([init.body]));
    if (!a) throw new TypeError("Failed to fetch");
    return new Response(JSON.stringify(a.body), { status: a.status });
  };
  g["XMLHttpRequest"] = class {
    upload = {};
    status = 0;
    responseText = "";
    onload?: () => void;
    onerror?: () => void;
    private url = "";
    open(_: string, url: string): void { this.url = url; }
    setRequestHeader(): void { /* not looked at */ }
    abort(): void { /* nothing is ever on the wire */ }
    send(body: Blob): void {
      void server.handle(this.url, body).then((a) => {
        if (!a) return this.onerror?.();
        this.status = a.status;
        this.responseText = JSON.stringify(a.body);
        this.onload?.();
      });
    }
  };
  // The waits between attempts, a thousand times shorter.
  g["setTimeout"] = (f: () => void, ms = 0) => saved.setTimeout(f, ms / 1000);
});
afterEach(() => { Object.assign(globalThis, saved); });

const bytes = Uint8Array.from({ length: 3500 }, (_, i) => i * 7);
const transfer = (): ReturnType<typeof createTransfer> =>
  createTransfer({ file: new File([bytes], "a.bin", { lastModified: 5 }), target: "P/B/T/V/a.bin", csrf: "c" });

test("a cut while the server checks is ridden out", async () => {
  for (const cuts of [["before", "before"], ["after"], [502, "after", "before"]] as Cut[][]) {
    server.landed = null;
    server.log = [];
    server.cuts = { complete: [...cuts] };
    assert.deepEqual(await transfer().start(), { landed: "x" });
    assert.deepEqual(server.landed, bytes);
    assert.equal(server.count("chunk"), 4);
    assert.equal(server.count("complete"), cuts.length + 1);
  }
});

test("after giving up, start() only asks for the last step again", async () => {
  for (const cut of ["before", "after"] as const) {
    server.landed = null;
    server.log = [];
    server.cuts = { complete: Array<Cut>(6).fill(cut) };
    const t = transfer();
    await assert.rejects(t.start(), (e) => e instanceof ApiError && e.code === "network");
    assert.equal(server.count("complete"), 6);
    server.log = [];
    assert.deepEqual(await t.start(), { landed: "x" });
    assert.deepEqual(server.log, ["complete"]);
    assert.deepEqual(server.landed, bytes);
  }
});

test("a session that is really gone starts over", async () => {
  server.cuts = { complete: Array<Cut>(6).fill("before") };
  const t = transfer();
  await assert.rejects(t.start());
  server.forget();
  server.log = [];
  assert.deepEqual(await t.start(), { landed: "x" });
  assert.deepEqual(server.log, ["complete", "init", "chunk", "chunk", "chunk", "chunk", "complete"]);
  assert.deepEqual(server.landed, bytes);
});

test("a clear refusal is not retried", async () => {
  server.landed = new Uint8Array(1);
  const t = transfer();
  await assert.rejects(t.start(), (e) => e instanceof ApiError && e.code === "target_exists");
  assert.equal(server.count("complete"), 1);
  assert.deepEqual(await t.start({ overwrite: true }), { landed: "x" });
  assert.equal(server.count("chunk"), 4);
});
