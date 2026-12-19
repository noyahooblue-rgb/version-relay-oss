// node --test web/src/lib/*.test.ts (Node strips the types).
import { test } from "node:test";
import assert from "node:assert/strict";
import { parseIPv4CIDR } from "./cidr.ts";

test("single address becomes /32", () => {
  const r = parseIPv4CIDR(" 203.0.113.7 ");
  assert.equal(r.valid, true);
  assert.equal(r.canonical, "203.0.113.7/32");
  assert.equal(r.count, 1);
});

test("host bits are cleared to the network address", () => {
  const r = parseIPv4CIDR("198.51.100.77/24");
  assert.equal(r.valid, true);
  assert.equal(r.canonical, "198.51.100.0/24");
  assert.equal(r.startIP, "198.51.100.0");
  assert.equal(r.endIP, "198.51.100.255");
  assert.equal(r.count, 256);
});

test("/16 is the widest accepted, /15 is refused with its range", () => {
  assert.equal(parseIPv4CIDR("192.0.2.0/16").valid, true);
  const r = parseIPv4CIDR("192.0.2.0/15");
  assert.equal(r.valid, false);
  assert.equal(r.count, 131072);
  assert.match(r.error ?? "", /最宽只允许 \/16/);
});

test("/0 does not overflow", () => {
  const r = parseIPv4CIDR("0.0.0.0/0");
  assert.equal(r.valid, false);
  assert.equal(r.count, 4294967296);
  assert.equal(r.endIP, "255.255.255.255");
});

test("malformed input is refused", () => {
  for (const bad of ["", "203.0.113", "203.0.113.256", "203.0.113.x", "203.0.113.0/33", "203.0.113.0/a", "203.0.113.4/8/9", "::1"]) {
    assert.equal(parseIPv4CIDR(bad).valid, false, bad);
  }
  assert.equal(parseIPv4CIDR("   ").valid === false && (parseIPv4CIDR("   ") as { empty?: true }).empty, true);
});
