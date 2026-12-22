// A few background threads shared by all uploads of the page.
import { prepareChunk, type ChunkData, type ChunkJob } from "./chunk.ts";
import { sha256js } from "./sha256.ts";

const WORKER_URL = "/static/dist/transfer-worker.js";

type Task = { job: ChunkJob; resolve: (r: ChunkData) => void; reject: (e: Error) => void };

const queue: Task[] = [];
const idle: Worker[] = [];
let started = 0;
let broken = typeof Worker === "undefined";

// One core stays free for the page.
const limit = (): number => Math.min(4, Math.max(1, (navigator.hardwareConcurrency || 2) - 1));

export function runChunk(job: ChunkJob): Promise<ChunkData> {
  return new Promise((resolve, reject) => {
    queue.push({ job, resolve, reject });
    pump();
  });
}

function inline(t: Task): void {
  prepareChunk(t.job, sha256js).then(t.resolve, t.reject);
}

function pump(): void {
  while (queue.length) {
    if (broken) {
      inline(queue.shift() as Task);
      continue;
    }
    let w = idle.pop();
    if (!w) {
      if (started >= limit()) return;
      try {
        w = new Worker(WORKER_URL);
        started++;
      } catch {
        broken = true;
        continue;
      }
    }
    run(w, queue.shift() as Task);
  }
}

function run(w: Worker, t: Task): void {
  w.onmessage = (e: MessageEvent<ChunkData | { error: string }>) => {
    idle.push(w);
    if ("error" in e.data) t.reject(new Error(e.data.error));
    else t.resolve(e.data);
    pump();
  };
  // The thread itself failed (script not loaded, out of memory): the
  // page does this chunk and the following ones.
  w.onerror = (e) => {
    e.preventDefault();
    w.terminate();
    started--;
    broken = true;
    inline(t);
    pump();
  };
  w.postMessage(t.job);
}
