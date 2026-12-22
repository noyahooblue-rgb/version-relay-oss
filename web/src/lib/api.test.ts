import { test } from "node:test";
import assert from "node:assert/strict";
import { ApiError, getJSON, postForm, postJSON } from "./api.ts";

// Review wkfecrs8 P2-2: changing the password from the top bar rotates
// the session's CSRF token (app.js VR.setCSRF). Requests must send the
// live token, not the one the page was rendered with.
function stub(): { sent: string[] } {
  const seen = { sent: [] as string[] };
  (globalThis as unknown as { fetch: unknown }).fetch = async (_u: string, init: { headers: Record<string, string> }) => {
    seen.sent.push(init.headers["X-CSRF-Token"] ?? "");
    return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
  };
  return seen;
}

test("requests send the rotated CSRF token from app.js", async () => {
  const seen = stub();
  (globalThis as unknown as { window: unknown }).window = { VRC: { csrf: "DEMO-ROTATED" } };
  await postJSON("/demo/x", "DEMO-PAGE");
  await postForm("/demo/y", "DEMO-PAGE", new FormData());
  assert.deepEqual(seen.sent, ["DEMO-ROTATED", "DEMO-ROTATED"]);
});

test("without app.js the page token is used", async () => {
  const seen = stub();
  (globalThis as unknown as { window: unknown }).window = {};
  await postJSON("/demo/x", "DEMO-PAGE");
  assert.deepEqual(seen.sent, ["DEMO-PAGE"]);
});

test("an unreachable server is reported with code network", async () => {
  const real = globalThis.fetch;
  globalThis.fetch = () => Promise.reject(new TypeError("Failed to fetch"));
  try {
    for (const call of [() => postJSON("/x", "t"), () => postForm("/x", "t", new FormData()), () => getJSON("/x")]) {
      await assert.rejects(call, (e: unknown) => e instanceof ApiError && e.code === "network" && e.status === 0);
    }
  } finally {
    globalThis.fetch = real;
  }
});
