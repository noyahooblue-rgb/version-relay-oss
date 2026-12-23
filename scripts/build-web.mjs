// Redesign v2 batch 6: bundles web/src into web/static/dist (embedded
// by go:embed, committed, so neither `go build` nor the deployment
// machine needs Node). `node scripts/build-web.mjs --check` rebuilds
// in memory and fails when the committed bundle differs from the
// sources — check.sh and CI run it.
import { build } from "esbuild";
import { readFileSync, writeFileSync, mkdirSync, existsSync } from "node:fs";
import { dirname } from "node:path";

const pages = {
  share: "web/src/share/main.tsx",
  "settings-access": "web/src/settings-access/main.tsx",
  "settings-naming": "web/src/settings-naming/main.tsx",
  browse: "web/src/browse/main.tsx",
  space: "web/src/space/main.tsx",
  audit: "web/src/audit/main.tsx",
  admin: "web/src/admin/main.tsx",
  "settings-jfrog": "web/src/settings-jfrog/main.tsx",
  diff: "web/src/diff/main.tsx",
  // Background thread of the upload (web/src/lib/transfer/pool.ts).
  "transfer-worker": "web/src/lib/transfer/worker.ts",
  // The upload itself, for web/static/upload.js.
  transfer: "web/src/lib/transfer/page.ts",
};
const check = process.argv.includes("--check");
let stale = [];

for (const [name, entry] of Object.entries(pages)) {
  const out = `web/static/dist/${name}.js`;
  const res = await build({
    entryPoints: [entry],
    bundle: true,
    minify: true,
    format: "iife",
    target: ["es2020"],
    jsx: "automatic",
    jsxImportSource: "preact",
    legalComments: "none",
    charset: "utf8",
    write: false,
    logLevel: "warning",
  });
  const code = res.outputFiles[0].text;
  if (check) {
    const cur = existsSync(out) ? readFileSync(out, "utf8") : "";
    if (cur !== code) stale.push(out);
  } else {
    mkdirSync(dirname(out), { recursive: true });
    writeFileSync(out, code);
    console.log(`${out}  ${code.length} bytes`);
  }
}
if (stale.length) {
  console.error("bundle out of date (run: npm run build):\n  " + stale.join("\n  "));
  process.exit(1);
}
