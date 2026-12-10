# rc5 Atlas acceptance (qm7zsdrk #411/#414)

`rc5_acceptance.py` is Atlas's black-box acceptance program for
batches 5/7/8. It drives a real exe over HTTP (Python standard
library only) and prints raw numbers plus PASS/FAIL/NOTE per check;
exit code 1 on any FAIL. Candidate-code authors do not edit it.
When merging, add its sha256 to `SHA256SUMS` to lock it under G-F.

```powershell
# Windows CI shape (reduced sizes, thresholds unchanged):
python acceptance\rc5_acceptance.py --exe .\version-relay.exe `
  --host <runner-non-loopback-ipv4> --scale ci --repo-root . `
  --work $env:RUNNER_TEMP\vr-acceptance --out-json acceptance-results.json

# Full #414 scale (1 GiB download, 20 x 500 MiB concurrent):
python acceptance\rc5_acceptance.py --exe .\version-relay.exe --scale full

# Wiring check only (never acceptance evidence):
python acceptance\rc5_acceptance.py --self-test
```

Covered: B5 sealed hot browse (100x100, snapshot steady state,
layer/version/layer-status x50, single-request P95 <= 50 ms hard
gate); B8 big download + Range + folder zip byte-exact with
Content-Length; B4 concurrent downloads during seal (throughput
drop < 5%, CPU/memory recorded); B7 chunked upload sequential /
out-of-order / retransmit / restart byte-exact with Complete timing
recorded; seal verify consistency + external-modification detection
+ Windows write-during-seal refusal; samplepkg compare against
expected-diff.md item-for-item.

Not covered here (printed NOT_COVERED): JFrog precheck digest-cache
hit and baseline timing (quality/bench/gb), export-legacy read-back
by the older build, vrstress concurrent (its own CI step), and
internal read-count properties (unit tests own those).
