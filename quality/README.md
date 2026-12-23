# Quality gates
- G-A browser smoke: quality/browser-smoke.mjs + .github/workflows/quality-gates.yml (screenshots artifact)
- UI consistency: quality/ui-consistency.mjs (native controls, nested boxes, translucent dialogs, headings against edges, table alignment; docs/design-system.md §8)
- Upload resume: quality/upload-resume.mjs (network loss, pause, lost completion answer, removal, reload; SHA-256 of every landed file; one-click publish sends only the ticked versions)
- Publish strip: quality/publish-strip.mjs (every phase of the dark strip on the publish page: title, buttons, steps and selection bar must agree; STRIP_OUT=dir saves light, dark and phone shots)
- Windows UI: .github/workflows/windows-ui.yml (Edge on windows-latest: dialog screenshots at 100/125/150% via quality/dialog-shots.mjs next to rc7, then the three browser checks above)
- G-B Artifactory speed: quality/artifactory-speed.sh + workflow job (Docker OSS/JCR, 600MB, 1.2x red, stop<=5s, no partial)
- G-E frontend static: eslint.config.mjs (no-undef/no-unused-vars) in CI
- G-F protected acceptance/: acceptance/SHA256SUMS checked in CI; any change = red
- G-G reproduction-first (policy kept in the maintainers' records); fuzz: internal/store/fuzz_splitrel_test.go

## Transport comparison v0.8.6 vs v0.9.0-rc2 (code-verified)

| | v0.8.6 | v0.9.0-rc2 |
|---|---|---|
| Transport | JFrog CLI subprocess `rt upload <file> <target>` per file (client.go Upload) | In-process HTTP default (EffectiveTransport: only explicit "cli" uses CLI); CLI only as fallback |
| Requests per file | CLI-internal (checksum deploy) | 1x GET /api/storage/<target> pre-check (+HEAD fallback) + 1x PUT, serial per file |
| Chunking | CLI-internal | None: single PUT, ContentLength=size, 512KiB file read-ahead, 256KiB socket buffers |
| Connection reuse | New CLI process per file | Pooled http.Client MaxIdleConns=16, PerHost=8, IdleConnTimeout=90s; HTTP/1.1 forced (TLSNextProto empty) |
| Proxy | CLI inherits process env (proxy vars pass through) | Custom http.Transport with Proxy unset = NO proxy, env HTTP_PROXY/HTTPS_PROXY ignored |
| Progress | Per-file | progressReader wraps body, ticker <=1/s |

## Baseline comparison (runs locally, not in public CI)

The comparisons against the previous field release need that release's
source, which exists only in the maintainers' private repository. They
are not run in the public CI; the `baseline-comparison` job and the G-B
step record them as SKIPPED in every run. The candidate-only gates still
run in public CI and must be green.

Local run, on a machine with the private repository:

1. In a clone of this repository, fetch the baseline tag from the private
   repository into the local clone only (never push it here):
   `git fetch <private-repo> tag <baseline-tag> --no-tags`
2. G-B with the unchanged 1.2x red line:
   `GB_BASELINE=compare BASE_REF=<baseline-tag> TARGET_REF=<candidate sha> bash quality/artifactory-speed.sh`
3. G-A browser smoke against the baseline build: build `<baseline-tag>` into
   `/tmp/version-relay` and run the "start server + smoke" and "G-A smoke"
   steps of `.github/workflows/quality-gates.yml` by hand (record only).
4. Windows upgrade from the field release: run the "Upgrade & rollback" step
   of `.github/workflows/windows-ci.yml` with the old exe built from
   `<baseline-tag>` instead of the candidate tree.

Post the raw output of each run on the ticket.

