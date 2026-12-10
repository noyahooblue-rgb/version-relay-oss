# G-B Artifactory speed bench (Atlas, qm7zsdrk #417/#418)

Windows-native bench comparing three builds — 0.8.6 (baseline), rc4,
9b candidate (5a99289) — against a local Artifactory through the real
JFrog CLI 1.39.7. Owned by Atlas; candidate-code authors do not edit
this directory.

## Scenarios (each build x each scenario x 3 repeats, order rotated)

| id | scenario | recorded |
|---|---|---|
| S1 | new 600 MB upload, unique content | wall s, CLI processes, remote queries |
| S2 | same 600 MB content, new version path (checksum hit) | wall s, CLI processes, remote queries |
| S3 | 100 small files | wall s, CLI processes, remote queries |
| S4 | 100 small files, proxy env set to the counting proxy | wall s, proxy request count (0 = red) |
| S5 | 600 MB upload stopped via the stop API | stop latency s, leftover CLI processes, remote partial |
| S6 | 200 historical versions + 1 new: full plan precheck | plan wall s, CLI processes, remote queries |

Red lines: per-scenario median of rc4 and of 9b each <= 1.2x the
0.8.6 median; S5 stop median <= 5 s, no leftover process, no remote
partial artefact. Targets (reported only): S3 median <= 5 s,
S2 median <= 3 s.

Remote queries are counted by a built-in counting forward proxy
(HTTP_PROXY/HTTPS_PROXY point at it for every scenario, so counts are
comparable; Artifactory must be reached via a proxy-eligible host
name/IP). CLI processes are counted by polling the process list for
the CLI image name and recording distinct PIDs. Nothing remote is
ever removed by this bench: every run writes under fresh
`DEMO-gb-<build>-<scenario>-r<repeat>-<stamp>` repositories and
cleanup is the operator's manual job.

## Real run (Windows, local Artifactory)

Prerequisites: the three exes; JFrog CLI 1.39.7 already configured
(`jfrog rt config`) against the local Artifactory; DEMO- repositories
either pre-created or creatable by the CLI identity; for the S5
remote-partial check, `GB_ART_TOKEN` or `GB_ART_USER`/`GB_ART_PASS`
in the environment. The runner's non-loopback IPv4 is passed as
`--host` so account IP binding stays enforced.

```powershell
.\quality\bench\gb\run_gb.ps1 `
  -Exe086 C:\vr\086\version-relay.exe `
  -ExeRc4 C:\vr\rc4\version-relay.exe `
  -Exe9b  C:\vr\9b\version-relay.exe `
  -JfrogCli C:\tools\jfrog.exe `
  -ArtUrl http://art-host:8082/artifactory `
  -HostIp <runner-non-loopback-ipv4>
```

Outputs under `gb-out/`: `gb-results.json` (every run + medians +
verdicts), `gb-results.csv`, `gb-table.md`, `logs/` (per-run server
logs). Exit code 1 = a red line was crossed.

## Dry run / self-test (any OS, touches nothing)

```powershell
python quality\bench\gb\gb_bench.py --dry-run
python quality\bench\gb\gb_bench.py --self-test
```

Dry-run prints the full rotated run plan and self-scans the bench
source for remote-removal CLI literals (must be clean). It invents
no numbers; a sandbox dry-run is not G-B evidence.
