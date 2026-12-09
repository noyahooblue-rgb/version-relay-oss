# VersionRelay Open API v1 调用示例（curl & PowerShell 5.1）

所有示例均使用虚构路径与占位令牌，不硬编码任何真实 IP 或凭据。

## 1. curl 端到端示例（入库 → 封版并发布 → 轮询状态）

```bash
export VR_HOST="http://your-version-relay-host:8080"
export VR_TOKEN="vr1_your_created_api_token"
TARGET="DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01"
FILE="./demo-app.jar"
SIZE=$(stat -c%s "$FILE")
SHA=$(sha256sum "$FILE" | awk '{print $1}')

# 1) 创建入库会话（带幂等键）
SID=$(curl -sfL -X POST "$VR_HOST/api/v1/ingest" \
  -H "Authorization: Bearer $VR_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{\"target_path\":\"$TARGET\",\"idempotency_key\":\"rel-b44-01\",\"files\":[{\"rel\":\"demo-app.jar\",\"size\":$SIZE,\"sha256\":\"$SHA\"}]}" \
  | python3 -c "import sys,json; print(json.load(sys.stdin)['session_id'])")

# 2) 流式上传单文件（支持 ?offset= 断点续传）
curl -sfL -X PUT "$VR_HOST/api/v1/ingest/$SID/files/demo-app.jar" \
  -H "Authorization: Bearer $VR_TOKEN" \
  --data-binary "@$FILE"

# 3) 完成入库（全量 SHA-256 校验后落盘）
curl -sfL -X POST "$VR_HOST/api/v1/ingest/$SID/complete" \
  -H "Authorization: Bearer $VR_TOKEN"

# 4) 封版并触发一键发布（publish=true 走 N9-08 全流程）
JOB=$(curl -sfL -X POST "$VR_HOST/api/v1/seal" \
  -H "Authorization: Bearer $VR_TOKEN" \
  -H "Content-Type: application/json" \
  -d "{\"path\":\"$TARGET\",\"publish\":true}" \
  | python3 -c "import sys,json; print(json.load(sys.stdin)['job_id'])")

# 5) 轮询任务状态直至 published
curl -sfL "$VR_HOST/api/v1/jobs/$JOB" -H "Authorization: Bearer $VR_TOKEN"
```

## 2. Windows PowerShell 5.1 端到端示例

```powershell
$VrHost  = "http://your-version-relay-host:8080"
$VrToken = "vr1_your_created_api_token"
$Headers = @{ Authorization = "Bearer $VrToken" }
$Target  = "DEMO-PROJ/DEMO-BATCH/正式版本/DEMO-G-APP_V01.1Y_B44.01"
$File    = ".\demo-app.jar"
$Size    = (Get-Item $File).Length
$Sha     = (Get-FileHash $File -Algorithm SHA256).Hash.ToLower()

# 1) 创建入库会话
$Body = @{
  target_path     = $Target
  idempotency_key = "rel-b44-01"
  files           = @(@{ rel = "demo-app.jar"; size = $Size; sha256 = $Sha })
} | ConvertTo-Json -Depth 4
$Sess = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/ingest" -Headers $Headers -ContentType "application/json" -Body $Body

# 2) 上传文件
Invoke-RestMethod -Method Put -Uri "$VrHost/api/v1/ingest/$($Sess.session_id)/files/demo-app.jar" -Headers $Headers -InFile $File

# 3) 完成入库
Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/ingest/$($Sess.session_id)/complete" -Headers $Headers

# 4) 封版并发布
$SealBody = @{ path = $Target; publish = $true } | ConvertTo-Json
$Job = Invoke-RestMethod -Method Post -Uri "$VrHost/api/v1/seal" -Headers $Headers -ContentType "application/json" -Body $SealBody

# 5) 查询任务与版本状态
Invoke-RestMethod -Method Get -Uri "$VrHost/api/v1/jobs/$($Job.job_id)" -Headers $Headers
Invoke-RestMethod -Method Get -Uri "$VrHost/api/v1/versions/$Target" -Headers $Headers
```

## 3. 可复用 Windows 冒烟脚本与 D1 幂等说明（0.9.1）

仓库提供可直接执行的 Windows PowerShell 5.1+ 冒烟脚本 `scripts/api-v1-smoke.ps1`（已在 `.github/workflows/windows-ci.yml` 的 `windows-latest` 真机环境接入自动校验）：

```powershell
.\scripts\api-v1-smoke.ps1 -VrHost "http://your-version-relay-host:8080" -VrToken "vr1_your_created_api_token"
```

- **D1 幂等语义**：对已封版版本再次调用 `POST /api/v1/seal` 时，`publish=false` 返回 `200 OK` 与当前状态（`already_sealed: true`）而不报错；`publish=true` 跳过重复封版并幂等启动发布（或直接返回进行中/已发布的流水线，`202 Accepted`）。
