<#
.SYNOPSIS
  VersionRelay Open API v1 Windows PowerShell 5.1+ end-to-end smoke script.
.DESCRIPTION
  Runs the documented API v1 flow (ingest -> idempotent replay -> PUT file ->
  complete -> seal publish=false -> D1 idempotent re-seal -> version status ->
  job status) against a live VersionRelay instance using fictional demo paths.
  No hardcoded IPs, hostnames, or credentials.
#>
param(
  [Parameter(Mandatory = $true)]
  [string]$VrHost,

  [Parameter(Mandatory = $true)]
  [string]$VrToken,

  [string]$Target = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01",

  [string]$PayloadFile = ""
)

$ErrorActionPreference = "Stop"

$VrHost = $VrHost.TrimEnd("/")
$Headers = @{ Authorization = "Bearer $VrToken" }

$tempPayload = $false
if ([string]::IsNullOrWhiteSpace($PayloadFile)) {
  $PayloadFile = Join-Path ([System.IO.Path]::GetTempPath()) ("vr-api-v1-smoke-" + [guid]::NewGuid().ToString("N") + ".jar")
  Set-Content -Path $PayloadFile -Value "demo-api-v1-smoke-artifact" -Encoding utf8 -NoNewline
  $tempPayload = $true
}

try {
  $Size = (Get-Item $PayloadFile).Length
  $Sha  = (Get-FileHash $PayloadFile -Algorithm SHA256).Hash.ToLower()
  $IdemKey = "smoke-" + [guid]::NewGuid().ToString("N").Substring(0, 12)

  # 1) Create ingest session
  $IngestBody = @{
    target_path     = $Target
    idempotency_key = $IdemKey
    files           = @(@{ rel = "demo-app.jar"; size = $Size; sha256 = $Sha })
  } | ConvertTo-Json -Depth 4
  $IngestBytes = [System.Text.Encoding]::UTF8.GetBytes($IngestBody)
  $Sess = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/ingest" -Headers $Headers -ContentType "application/json; charset=utf-8" -Body $IngestBytes
  if (-not $Sess.session_id) { throw "ingest create did not return session_id" }
  Write-Host "api-v1 smoke: ingest session created ($($Sess.session_id))"

  # 1b) Idempotent replay returns same session_id with replayed=true
  $Replay = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/ingest" -Headers $Headers -ContentType "application/json; charset=utf-8" -Body $IngestBytes
  if ($Replay.session_id -ne $Sess.session_id -or -not $Replay.replayed) {
    throw "ingest idempotent replay failed: got session=$($Replay.session_id) replayed=$($Replay.replayed)"
  }

  # 2) Upload file
  $PutResp = Invoke-RestMethod -Method Put -Uri "$VrHost/api/v1/ingest/$($Sess.session_id)/files/demo-app.jar" -Headers $Headers -InFile $PayloadFile
  if ($PutResp.received -ne $Size) { throw "upload received=$($PutResp.received), want $Size" }

  # 3) Complete ingest
  $CompResp = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/ingest/$($Sess.session_id)/complete" -Headers $Headers
  if ($CompResp.status -ne "ingested") { throw "complete status=$($CompResp.status), want ingested" }
  Write-Host "api-v1 smoke: ingest completed (files=$($CompResp.file_count))"

  # 4) Seal (publish=false)
  $SealBody = @{ path = $Target; publish = $false } | ConvertTo-Json
  $SealBytes = [System.Text.Encoding]::UTF8.GetBytes($SealBody)
  $Job1 = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/seal" -Headers $Headers -ContentType "application/json; charset=utf-8" -Body $SealBytes
  if ($Job1.status -ne "sealed" -or -not $Job1.manifest_sha256) {
    throw "seal failed: status=$($Job1.status) sha=$($Job1.manifest_sha256)"
  }
  Write-Host "api-v1 smoke: sealed (job=$($Job1.job_id))"

  # 4b) D1 idempotent re-seal (publish=false on already-sealed returns 200 + already_sealed=true)
  $Job2 = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/seal" -Headers $Headers -ContentType "application/json; charset=utf-8" -Body $SealBytes
  if ($Job2.status -ne "sealed" -or -not $Job2.already_sealed -or $Job2.manifest_sha256 -ne $Job1.manifest_sha256) {
    throw "D1 idempotent seal failed: status=$($Job2.status) already_sealed=$($Job2.already_sealed)"
  }
  Write-Host "api-v1 smoke: D1 idempotent re-seal ok (already_sealed=true)"

  # 5) Query job and version status
  $JobStatus = Invoke-RestMethod -Method Get -Uri "$VrHost/api/v1/jobs/$($Job1.job_id)" -Headers $Headers
  if ($JobStatus.status -ne "sealed") { throw "job status=$($JobStatus.status), want sealed" }

  $EncodedTarget = ($Target -split "/" | ForEach-Object { [uri]::EscapeDataString($_) }) -join "/"
  $VerStatus = Invoke-RestMethod -Method Get -Uri "$VrHost/api/v1/versions/$EncodedTarget" -Headers $Headers
  if ($VerStatus.status -ne "sealed" -or $VerStatus.manifest_sha256 -ne $Job1.manifest_sha256) {
    throw "version status mismatch: status=$($VerStatus.status) sha=$($VerStatus.manifest_sha256)"
  }
  Write-Host "api-v1 smoke: all checks passed"
} finally {
  if ($tempPayload -and (Test-Path $PayloadFile)) {
    Remove-Item -Force $PayloadFile -ErrorAction SilentlyContinue
  }
}
