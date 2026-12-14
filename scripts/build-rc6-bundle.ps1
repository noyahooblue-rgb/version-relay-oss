<#
.SYNOPSIS
  Build a self-contained Windows rc6 VersionRelay release bundle (with 升级.bat /
  回退.bat at bundle root matching %~dp0, bundled tools\jfrog\jfrog.exe, minimal
  Java 17 tools\jre, tools\vineflower.jar, and SHA256SUMS covering exe + tools\).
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
    & $GoExe build -trimpath -ldflags "-s -w -X main.Version=$Version" -o "$stage\version-relay.exe" .
    if ($LASTEXITCODE -ne 0) { throw "go build failed" }
  } finally { Pop-Location }

  Copy-Item "$repoRoot\version-relay.example.yaml" "$stage\version-relay.example.yaml"
  if (Test-Path "$repoRoot\docs") { Copy-Item "$repoRoot\docs\*" "$stage\docs\" -Recurse -Force }
  if (Test-Path "$repoRoot\ops") { Copy-Item "$repoRoot\ops\*" "$stage\ops\" -Recurse -Force }
  # 升级.bat / 回退.bat use %~dp0 as the deployment root (rc5 convention), so
  # place them at the bundle root; keep helper scripts under scripts\.
  Copy-Item "$repoRoot\scripts\升级.bat" "$stage\升级.bat"
  Copy-Item "$repoRoot\scripts\回退.bat" "$stage\回退.bat"
  foreach ($helper in @("upload_version.sh", "upload_version.conf.example", "api-v1-smoke.ps1")) {
    $src = Join-Path "$repoRoot\scripts" $helper
    if (Test-Path $src) { Copy-Item $src "$stage\scripts\" }
  }

  if ($JfrogExe -and (Test-Path $JfrogExe)) {
    New-Item -ItemType Directory -Force -Path "$stage\tools\jfrog" | Out-Null
    Copy-Item $JfrogExe "$stage\tools\jfrog\jfrog.exe"
  }
  if ($VineflowerJar -and (Test-Path $VineflowerJar)) {
    Copy-Item $VineflowerJar "$stage\tools\vineflower.jar"
  }
  if ($JreDir -and (Test-Path $JreDir)) {
    Copy-Item $JreDir "$stage\tools\jre" -Recurse -Force
  }

  # Ensure every .bat in the bundle has pure CRLF line endings (cmd.exe / G-H requirement)
  Get-ChildItem "$stage" -Recurse -File -Filter "*.bat" | ForEach-Object {
    $txt = [System.IO.File]::ReadAllText($_.FullName, [System.Text.UTF8Encoding]::new($false))
    $txt = ($txt -replace "`r`n", "`n") -replace "`n", "`r`n"
    [System.IO.File]::WriteAllText($_.FullName, $txt, [System.Text.UTF8Encoding]::new($false))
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
