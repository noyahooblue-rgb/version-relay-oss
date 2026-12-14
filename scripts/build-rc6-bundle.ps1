<#
.SYNOPSIS
  Build a self-contained Windows rc6 VersionRelay release bundle (with bundled tools\:
  jfrog.exe, minimal Java 17 jre, vineflower.jar, and SHA256SUMS covering exe + tools\).
#>
param(
  [string]$Version = "0.9.0-rc6",
  [string]$OutZip = ".\version-relay-v0.9.0-rc6.zip",
  [string]$GoExe = "go",
  [string]$JfrogExe = "",
  [string]$JreDir = "",
  [string]$VineflowerJar = ""
)

$ErrorActionPreference = "Stop"
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$stage = Join-Path ([System.IO.Path]::GetTempPath()) ("vr-rc6-stage-" + [guid]::NewGuid().ToString("N").Substring(0, 8))
New-Item -ItemType Directory -Force -Path "$stage\docs", "$stage\ops", "$stage\scripts", "$stage\tools" | Out-Null

try {
  Push-Location $repoRoot
  try {
    $env:CGO_ENABLED = "0"
    & $GoExe build -ldflags "-s -w -X main.version=$Version" -o "$stage\version-relay.exe" .
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
  } finally { Pop-Location }

  Copy-Item "$repoRoot\version-relay.example.yaml" "$stage\version-relay.example.yaml"
  if (Test-Path "$repoRoot\docs") { Copy-Item "$repoRoot\docs\*" "$stage\docs\" -Recurse -Force }
  if (Test-Path "$repoRoot\ops") { Copy-Item "$repoRoot\ops\*" "$stage\ops\" -Recurse -Force }
  Copy-Item "$repoRoot\scripts\升级.bat" "$stage\scripts\"
  Copy-Item "$repoRoot\scripts\回退.bat" "$stage\scripts\"

  if ($JfrogExe -and (Test-Path $JfrogExe)) {
    Copy-Item $JfrogExe "$stage\tools\jfrog.exe"
  }
  if ($VineflowerJar -and (Test-Path $VineflowerJar)) {
    Copy-Item $VineflowerJar "$stage\tools\vineflower.jar"
  }
  if ($JreDir -and (Test-Path $JreDir)) {
    Copy-Item $JreDir "$stage\tools\jre" -Recurse -Force
  }

  # Generate SHA256SUMS covering version-relay.exe and every file under tools\
  $lines = New-Object System.Collections.Generic.List[string]
  $exeHash = (Get-FileHash -Algorithm SHA256 "$stage\version-relay.exe").Hash.ToLower()
  $lines.Add("$exeHash  version-relay.exe")
  Get-ChildItem "$stage\tools" -Recurse -File | Sort-Object FullName | ForEach-Object {
    $rel = $_.FullName.Substring($stage.Length + 1).Replace("\", "/")
    $h = (Get-FileHash -Algorithm SHA256 $_.FullName).Hash.ToLower()
    $lines.Add("$h  $rel")
  }
  [System.IO.File]::WriteAllLines("$stage\SHA256SUMS", $lines, [System.Text.UTF8Encoding]::new($false))

  $outFull = [System.IO.Path]::GetFullPath($OutZip)
  if (Test-Path $outFull) { Remove-Item -Force $outFull }
  Add-Type -AssemblyName System.IO.Compression.FileSystem
  [System.IO.Compression.ZipFile]::CreateFromDirectory($stage, $outFull, [System.IO.Compression.CompressionLevel]::Optimal, $false)
  Write-Host "Built bundle: $outFull ($($lines.Count) SHA256SUMS entries)"
} finally {
  if (Test-Path $stage) { Remove-Item -Recurse -Force $stage }
}
