# G-B bench entry point (Windows). Thin wrapper over gb_bench.py so
# the operator command is one line; all logic lives in the Python.
param(
  [Parameter(Mandatory = $true)][string]$Exe086,
  [Parameter(Mandatory = $true)][string]$ExeRc4,
  [Parameter(Mandatory = $true)][string]$Exe9b,
  [string]$JfrogCli = "jfrog.exe",
  [string]$ArtUrl = "",
  [string]$RepoPrefix = "DEMO-gb-",
  [string]$ServerId = "",
  [string]$HostIp = "127.0.0.1",
  [int]$Repeats = 3,
  [string]$Out = "gb-out",
  [string]$Work = "gb-work"
)
$ErrorActionPreference = "Stop"
$bench = Join-Path $PSScriptRoot "gb_bench.py"
$py = (Get-Command python -ErrorAction SilentlyContinue)
if (-not $py) { $py = Get-Command py -ErrorAction Stop }
& $py.Source $bench `
  --exe-086 $Exe086 --exe-rc4 $ExeRc4 --exe-9b $Exe9b `
  --jfrog-cli $JfrogCli --art-url $ArtUrl --repo-prefix $RepoPrefix `
  --server-id $ServerId --host $HostIp --repeats $Repeats `
  --out $Out --work $Work
exit $LASTEXITCODE
