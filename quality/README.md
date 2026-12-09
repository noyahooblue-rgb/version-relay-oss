# Quality gates
- G-A browser smoke: quality/browser-smoke.mjs + .github/workflows/quality-gates.yml (screenshots artifact)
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
