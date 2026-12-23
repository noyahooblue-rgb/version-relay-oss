@echo off
chcp 65001 >nul
setlocal enabledelayedexpansion

REM ============================================================================
REM VersionRelay 一键升级与自动回滚脚本（总体设计 v1.2 / 拍板 14 / N9-15）
REM 原则：
REM   1. 从 version-relay.yaml 读取真实 data_dir 与 listen，不硬编码数据目录或 IP
REM   2. 白名单备份：配置文件 + 核心小体积元数据（users/space/seals/seal-archive/
REM      jfrog-tasks/jfrog-cli-home/令牌与访问策略/快照索引），显式排除
REM      trash/、tmp/、diff/blobs/、pkgindex/ 与 storage.root，保留最近 3 份
REM   3. 绝不删除 data_dir 与 storage.root 中的任何文件，绝不覆盖/删除 logs/
REM   4. 停服务 -> 换 exe -> 启动 -> 核对 version 子命令与 /api/health
REM   5. 任一步失败自动换回旧 exe 并重启，全过程同时输出到屏幕与 upgrade-*.log
REM ============================================================================

set "BASE_DIR=%~dp0"
if "%BASE_DIR:~-1%"=="\" set "BASE_DIR=%BASE_DIR:~0,-1%"

if "!VR_SERVICE_NAME!"=="" (set "SVC_NAME=VersionRelay") else (set "SVC_NAME=!VR_SERVICE_NAME!")
if "!VR_RUN_MODE!"=="" (set "RUN_MODE=service") else (set "RUN_MODE=!VR_RUN_MODE!")
if "!VR_CONFIG_FILE!"=="" (set "CFG_FILE=!BASE_DIR!\version-relay.yaml") else (set "CFG_FILE=!VR_CONFIG_FILE!")

set "EXE_CUR=%BASE_DIR%\version-relay.exe"
if not "%~1"=="" (
    set "EXE_NEW=%~1"
) else (
    set "EXE_NEW=!BASE_DIR!\version-relay.exe.new"
)
set "EXE_BAK=%BASE_DIR%\version-relay.exe.prev"
REM rc6: 发布包自带 tools\（jfrog CLI 等）。新版 tools 取自新 exe 同目录下的 tools\
REM （传参时），或部署目录下的 tools.new\（未传参时）；旧 tools\ 改名为 tools.prev 留作回滚。
if not "%~1"=="" (
    set "TOOLS_NEW=%~dp1tools"
) else (
    set "TOOLS_NEW=!BASE_DIR!\tools.new"
)
set "TOOLS_CUR=%BASE_DIR%\tools"
set "TOOLS_BAK=%BASE_DIR%\tools.prev"
set "TOOLS_SWAPPED=0"

set "TMP_KV=%TEMP%\vr-upgrade-kv-%RANDOM%-%RANDOM%.tmp"
powershell -NoProfile -Command "Write-Output ('TS='+(Get-Date -Format 'yyyyMMdd-HHmmss')); Write-Output ('NOW_EPOCH='+[DateTimeOffset]::UtcNow.ToUnixTimeSeconds())" > "%TMP_KV%"
for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
    if "%%A"=="TS" set "TS=%%B"
    if "%%A"=="NOW_EPOCH" set "NOW_EPOCH=%%B"
)
del /Q "%TMP_KV%" >nul 2>&1

set "LOG_FILE=%BASE_DIR%\upgrade-%TS%.log"
set "BAK_DIR=%BASE_DIR%\upgrade-backup-%TS%"

call :log "===================================================================="
call :log "VersionRelay 升级开始 (%TS%)"
call :log "安装目录: %BASE_DIR%"
call :log "运行模式: %RUN_MODE% (服务名: %SVC_NAME%)"
call :log "配置文件: %CFG_FILE%"
call :log "新版本文件: %EXE_NEW%"
call :log "===================================================================="

if not exist "!EXE_NEW!" (
    call :log "[ERROR] 未找到新版本程序: !EXE_NEW!"
    call :log "[HINT] 请将新版本放为 version-relay.exe.new，或作为第一个参数传入路径。"
    goto :fail_no_rollback
)

if not exist "!CFG_FILE!" (
    call :log "[ERROR] 未找到配置文件: !CFG_FILE!"
    goto :fail_no_rollback
)

REM 校验新版本可执行文件（使用 version 子命令，绝不使用 --version）
set "PRE_NEW_VER="
"%EXE_NEW%" version > "%TMP_KV%" 2>&1
if errorlevel 1 (
    set /p PRE_NEW_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    call :log "[ERROR] 新版本 exe 无法执行 version 子命令，已中止升级: !PRE_NEW_VER!"
    goto :fail_no_rollback
)
set /p PRE_NEW_VER=<"%TMP_KV%"
del /Q "%TMP_KV%" >nul 2>&1
if "!PRE_NEW_VER!"=="" (
    call :log "[ERROR] 新版本 exe 自报版本号为空，已中止升级。"
    goto :fail_no_rollback
)
call :log "[CHECK] 新版本预检通过: !PRE_NEW_VER!"

REM rc6 B5 P2-4/P2-5: 校验 SHA256SUMS（含 tools\）
set "SUMS_FILE="
for %%I in ("!EXE_NEW!") do set "NEW_DIR=%%~dpI"
if exist "!NEW_DIR!SHA256SUMS" set "SUMS_FILE=!NEW_DIR!SHA256SUMS"
if "!SUMS_FILE!"=="" if exist "!BASE_DIR!\SHA256SUMS" set "SUMS_FILE=!BASE_DIR!\SHA256SUMS"
if not "!SUMS_FILE!"=="" goto :do_verify_sums
if exist "!TOOLS_NEW!" (
    call :log "[ERROR] 检测到新版 tools\（!TOOLS_NEW!），但未找到 SHA256SUMS，已中止升级。"
    goto :fail_no_rollback
)
call :log "[WARN] 未找到 SHA256SUMS，跳过哈希校验（仅替换 exe）；建议随发布包附带 SHA256SUMS。"
goto :after_verify_sums
:do_verify_sums
call :log "[CHECK] 校验 SHA256SUMS（含 tools\）: !SUMS_FILE!"
powershell -NoProfile -Command "$sums=$env:SUMS_FILE; $newExe=$env:EXE_NEW; $newTools=$env:TOOLS_NEW; $sumsDir=Split-Path -Parent $sums; $checked=0; foreach($line in [IO.File]::ReadAllLines($sums,[Text.Encoding]::UTF8)){ $t=$line.Trim(); if($t -eq '' -or $t.StartsWith('#')){continue}; $parts=$t -split '\s+',2; if($parts.Count -ne 2){ Write-Output ('BAD_LINE: '+$t); exit 1 }; $want=$parts[0].ToLower(); $rel=$parts[1].TrimStart('*').Replace('\','/'); while($rel.StartsWith('./')){$rel=$rel.Substring(2)}; if($rel -ieq 'version-relay.exe'){ $target=$newExe } elseif($rel.ToLower().StartsWith('tools/')){ if(Test-Path -LiteralPath $newTools){ $target=Join-Path $newTools ($rel.Substring(6).Replace('/','\')) } else { $target=Join-Path $sumsDir ($rel.Replace('/','\')) } } else { $target=Join-Path $sumsDir ($rel.Replace('/','\')) }; if(-not (Test-Path -LiteralPath $target)){ Write-Output ('MISSING: '+$rel+' -> '+$target); exit 1 }; $sha=[Security.Cryptography.SHA256]::Create(); $fs=[IO.File]::OpenRead($target); $got=[BitConverter]::ToString($sha.ComputeHash($fs)).Replace('-','').ToLower(); $fs.Close(); $sha.Dispose(); if($got -ne $want){ Write-Output ('MISMATCH: '+$rel+' got=' + $got + ' want=' + $want); exit 1 }; $checked++ }; Write-Output ('SHA256SUMS_OK: '+$checked)" > "%TMP_KV%" 2>&1
set "SUMS_RC=!errorlevel!"
type "%TMP_KV%" >> "!LOG_FILE!" 2>&1
if not "!SUMS_RC!"=="0" (
    type "%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    call :log "[ERROR] SHA256SUMS 校验失败（exe 或 tools\ 损坏/缺失），已中止升级。"
    goto :fail_no_rollback
)
del /Q "%TMP_KV%" >nul 2>&1
:after_verify_sums

set "OLD_VER=unknown"
if exist "!EXE_CUR!" (
    "!EXE_CUR!" version > "%TMP_KV%" 2>&1
    set "OLD_VER="
    set /p OLD_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    if "!OLD_VER!"=="" set "OLD_VER=unknown"
)
call :log "[CHECK] 当前版本自报: !OLD_VER!"

REM 从 version-relay.yaml 解析真实 data_dir 与健康检查地址
set "DATA_DIR="
set "HEALTH_URL="
set "CFG_SVC="
powershell -NoProfile -Command "$cfgPath=$env:CFG_FILE; $base=$env:BASE_DIR; $sec=''; $dataDir=''; $listen=':8080'; $tls=''; $svcName=''; $dq=[char]34; $sq=[char]39; $bs=[char]92; foreach($line in Get-Content -LiteralPath $cfgPath -Encoding UTF8){ $t=$line.Trim(); if($t -eq '' -or $t.StartsWith('#')){continue}; if($line -match '^([a-zA-Z0-9_]+)\s*:'){ $sec=$Matches[1]; continue }; if($line -match '^\s+([a-zA-Z0-9_]+)\s*:\s*(.*)$'){ $k=$Matches[1]; $v=$Matches[2].Trim(); if($v.StartsWith($dq)){ $i=$v.IndexOf($dq,1); if($i -gt 0){$v=$v.Substring(1,$i-1)}; $v=$v.Replace($bs+$bs,$bs) } elseif($v.StartsWith($sq)){ $i=$v.IndexOf($sq,1); if($i -gt 0){$v=$v.Substring(1,$i-1)} } else { $v=($v -split '\s+#',2)[0].Trim() }; if($sec -eq 'storage' -and $k -eq 'data_dir'){$dataDir=$v}; if($sec -eq 'server' -and $k -eq 'listen' -and $v -ne ''){$listen=$v}; if($sec -eq 'server' -and $k -eq 'tls_cert_file'){$tls=$v}; if($sec -eq 'instance' -and $k -eq 'service_name'){$svcName=$v} } }; if([string]::IsNullOrWhiteSpace($dataDir)){ $dataDir=Join-Path $base 'data' } elseif(-not [System.IO.Path]::IsPathRooted($dataDir)){ $dataDir=[System.IO.Path]::GetFullPath((Join-Path $base $dataDir)) }; $scheme=if($tls -ne ''){'https'}else{'http'}; $addr=$listen; if($addr.StartsWith(':')){$addr='127.0.0.1'+$addr} elseif($addr.StartsWith('0.0.0.0:')){$addr='127.0.0.1:'+$addr.Substring(8)}; Write-Output ('DATA_DIR='+$dataDir); Write-Output ('HEALTH_URL='+$scheme+'://'+$addr+'/api/health'); Write-Output ('CFG_SVC='+$svcName)" > "%TMP_KV%"
for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
    if "%%A"=="DATA_DIR" set "DATA_DIR=%%B"
    if "%%A"=="HEALTH_URL" set "HEALTH_URL=%%B"
    if "%%A"=="CFG_SVC" set "CFG_SVC=%%B"
)
del /Q "%TMP_KV%" >nul 2>&1
if not "%VR_HEALTH_URL%"=="" set "HEALTH_URL=%VR_HEALTH_URL%"
REM 服务名：环境变量 VR_SERVICE_NAME 优先，其次配置 instance.service_name，都没有用 VersionRelay。
REM 一台机器装多套时，靠它保证只停、只启动本目录这一套的服务。
if "!VR_SERVICE_NAME!"=="" if not "!CFG_SVC!"=="" set "SVC_NAME=!CFG_SVC!"
call :log "[CHECK] 服务名: !SVC_NAME!"

REM 停或启动之前先核对：这个服务登记的程序必须在本目录。配置漏改服务名、或写法本脚本
REM 读不到时，上面得到的会是另一套安装的服务名，这里拦下，不动那一套。
if /I "!RUN_MODE!"=="process" goto :svc_owner_ok
set "SVC_OWNER="
set "SVC_EXE="
powershell -NoProfile -Command "$n=$env:SVC_NAME; $dq=[char]34; $owner='unknown'; $p=''; try{ $s=@(Get-CimInstance Win32_Service -ErrorAction Stop | Where-Object { $_.Name -ieq $n }); if($s.Count -eq 0){ $owner='none' } else { $owner='other'; $p=([string]$s[0].PathName).Trim(); if($p.StartsWith($dq)){ $p=$p.Substring(1); $i=$p.IndexOf($dq); if($i -ge 0){$p=$p.Substring(0,$i)} } elseif($p -match '^(.+?\.exe)(\s|$)'){ $p=$Matches[1] }; $fso=New-Object -ComObject Scripting.FileSystemObject; $a=$fso.GetFolder([IO.Path]::GetDirectoryName($p)).ShortPath; $b=$fso.GetFolder($env:BASE_DIR).ShortPath; if($a -ieq $b){ $owner='self' } } }catch{}; Write-Output ('SVC_OWNER='+$owner); Write-Output ('SVC_EXE='+$p)" > "%TMP_KV%"
for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
    if "%%A"=="SVC_OWNER" set "SVC_OWNER=%%B"
    if "%%A"=="SVC_EXE" set "SVC_EXE=%%B"
)
del /Q "%TMP_KV%" >nul 2>&1
if "!SVC_OWNER!"=="self" goto :svc_owner_ok
if "!SVC_OWNER!"=="none" goto :svc_owner_ok
call :log "[ERROR] 服务 !SVC_NAME! 不是本目录这一套（或查不到归属），已中止，未做任何改动。它登记的程序: !SVC_EXE!"
call :log "[HINT] 请在 version-relay.yaml 里分两行写：instance: 一行，下一行缩进写 service_name: 本套的服务名。"
goto :fail_no_rollback
:svc_owner_ok

if "!DATA_DIR!"=="" (
    call :log "[ERROR] 无法从配置文件解析 data_dir。"
    goto :fail_no_rollback
)
call :log "[CHECK] 解析到真实 data_dir: %DATA_DIR%"
call :log "[CHECK] 健康检查地址: %HEALTH_URL%"

REM ============================================================================
REM Step 1: 白名单自动备份配置与核心元数据（排除 trash/tmp/diff\blobs/pkgindex/storage.root）
REM ============================================================================
call :log "[1/5] 白名单备份配置与核心元数据到 %BAK_DIR%..."
call :log "      排除项: trash/、tmp/、diff/blobs/、pkgindex/、storage.root（绝不触碰）"
mkdir "%BAK_DIR%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 创建备份目录失败: !BAK_DIR!"
    goto :fail_no_rollback
)

copy /Y "%CFG_FILE%" "%BAK_DIR%\version-relay.yaml" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 备份配置文件失败: !CFG_FILE!"
    goto :fail_no_rollback
)

if exist "!TOOLS_CUR!\" (
    xcopy /E /I /Y /Q "!TOOLS_CUR!" "!BAK_DIR!\tools" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[ERROR] 备份 tools\ 到备份目录失败"
        goto :fail_no_rollback
    )
)

if exist "!EXE_CUR!" (
    copy /Y "!EXE_CUR!" "!BAK_DIR!\version-relay.exe" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[ERROR] 备份当前 exe 到备份目录失败"
        goto :fail_no_rollback
    )
)

mkdir "%BAK_DIR%\data" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 创建备份数据目录失败: !BAK_DIR!\data"
    goto :fail_no_rollback
)
if exist "!DATA_DIR!" (
    REM 白名单单文件：用户、空间、令牌、访问策略、文件元数据、JFrog目标与复检、回收区索引
    for %%F in (users.json space.json api_tokens.json access-policy.json filemeta.json jfrog-targets.json jfrog-rechecks.json trash-index.json vr.db vr.db-wal) do (
        if exist "!DATA_DIR!\%%F" (
            copy /Y "!DATA_DIR!\%%F" "!BAK_DIR!\data\%%F" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "[ERROR] 白名单文件备份失败: %%F，中止升级（未停服务、未替换 exe）。"
                goto :fail_no_rollback
            )
            call :log "      + 备份文件: %%F"
        )
    )
    REM 白名单子目录：封版记录与归档、JFrog任务与流水线、CLI配置
    for %%D in (seals seal-archive jfrog-tasks jfrog-cli-home) do (
        if exist "!DATA_DIR!\%%D" (
            xcopy /E /I /Y /Q "!DATA_DIR!\%%D" "!BAK_DIR!\data\%%D" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "[ERROR] 白名单目录备份失败: %%D\，中止升级（未停服务、未替换 exe）。"
                goto :fail_no_rollback
            )
            call :log "      + 备份目录: %%D\"
        )
    )
    REM 白名单快照索引与报告：显式排除 diff\blobs\
    if exist "!DATA_DIR!\diff" (
        mkdir "!BAK_DIR!\data\diff" >> "!LOG_FILE!" 2>&1
        if errorlevel 1 (
            call :log "[ERROR] 创建备份目录失败: !BAK_DIR!\data\diff"
            goto :fail_no_rollback
        )
        for %%F in (config.json state.json) do (
            if exist "!DATA_DIR!\diff\%%F" (
                copy /Y "!DATA_DIR!\diff\%%F" "!BAK_DIR!\data\diff\%%F" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 白名单快照文件备份失败: diff\%%F，中止升级（未停服务、未替换 exe）。"
                    goto :fail_no_rollback
                )
                call :log "      + 备份文件: diff\%%F"
            )
        )
        for %%D in (snapshots reports) do (
            if exist "!DATA_DIR!\diff\%%D" (
                xcopy /E /I /Y /Q "!DATA_DIR!\diff\%%D" "!BAK_DIR!\data\diff\%%D" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 白名单快照目录备份失败: diff\%%D\，中止升级（未停服务、未替换 exe）。"
                    goto :fail_no_rollback
                )
                call :log "      + 备份目录: diff\%%D\"
            )
        )
    )
) else (
    call :log "[WARN] data_dir 尚不存在（首次运行环境），跳过元数据文件复制。"
)

REM 记录备份基线元信息（供 回退.bat 检测升级后是否新增审计/封版记录）
powershell -NoProfile -Command "$dataDir=$env:DATA_DIR; $bakDir=$env:BAK_DIR; $auditCount=0; $auditBytes=0; $auditLatest=0; $logsDir=Join-Path $dataDir 'logs'; if(Test-Path -LiteralPath $logsDir){ Get-ChildItem -LiteralPath $logsDir -Filter 'audit-*.jsonl' -File -ErrorAction SilentlyContinue | ForEach-Object { $auditCount++; $auditBytes+=$_.Length; $ep=[DateTimeOffset]::new($_.LastWriteTimeUtc).ToUnixTimeSeconds(); if($ep -gt $auditLatest){$auditLatest=$ep} } }; $sealCount=0; $sealLatest=0; $sealsDir=Join-Path $dataDir 'seals'; if(Test-Path -LiteralPath $sealsDir){ Get-ChildItem -LiteralPath $sealsDir -Recurse -File -ErrorAction SilentlyContinue | ForEach-Object { $sealCount++; $ep=[DateTimeOffset]::new($_.LastWriteTimeUtc).ToUnixTimeSeconds(); if($ep -gt $sealLatest){$sealLatest=$ep} } }; $lines=[string[]]@('BACKUP_TS='+$env:TS; 'BACKUP_EPOCH='+$env:NOW_EPOCH; 'OLD_VERSION='+$env:OLD_VER; 'NEW_VERSION='+$env:PRE_NEW_VER; 'DATA_DIR='+$dataDir; 'CFG_FILE='+$env:CFG_FILE; 'AUDIT_COUNT='+$auditCount; 'AUDIT_BYTES='+$auditBytes; 'AUDIT_LATEST_EPOCH='+$auditLatest; 'SEAL_COUNT='+$sealCount; 'SEAL_LATEST_EPOCH='+$sealLatest); [System.IO.File]::WriteAllLines((Join-Path $bakDir 'backup-meta.txt'), $lines, [System.Text.UTF8Encoding]::new($false))" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 写入 backup-meta.txt 失败，中止升级（未停服务、未替换 exe）。"
    goto :fail_no_rollback
)

REM 仅清理超出最近 3 份的旧升级备份目录（严格限定 BASE_DIR\upgrade-backup-*，绝不触碰 data_dir 或 storage.root）
powershell -NoProfile -Command "$base=$env:BASE_DIR; $dirs=Get-ChildItem -LiteralPath $base -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -match '^upgrade-backup-\d{8}-\d{6}$' } | Sort-Object Name -Descending; if($dirs.Count -gt 3){ $dirs | Select-Object -Skip 3 | ForEach-Object { if($_.Parent.FullName.TrimEnd('\') -ieq $base.TrimEnd('\')){ Remove-Item -LiteralPath $_.FullName -Recurse -Force; Write-Output ('      - 清理超期旧备份: '+$_.Name) } } }" >> "%LOG_FILE%" 2>&1
call :log "[1/5] 白名单备份完成（保留最近 3 份 upgrade-backup-*）。"

REM ============================================================================
REM Step 2: 停止服务
REM ============================================================================
call :log "[2/5] 停止服务..."
call :stop_runtime
if errorlevel 1 (
    call :log "[ERROR] 停止服务超时或失败，升级中止（尚未替换 exe）。"
    goto :fail_no_rollback
)

REM ============================================================================
REM Step 3: 备份旧 exe 并替换为新 exe
REM ============================================================================
call :log "[3/5] 替换可执行文件..."
if exist "!EXE_CUR!" (
    copy /Y "!EXE_CUR!" "!EXE_BAK!" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[ERROR] 备份旧 exe 失败"
        goto :rollback
    )
)
copy /Y "%EXE_NEW%" "%EXE_CUR%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 替换新 exe 失败（请确认服务已完全停止且无杀毒占用）"
    goto :rollback
)
if not exist "!TOOLS_NEW!\" (
    call :log "      未找到新版 tools（!TOOLS_NEW!），保留现有 tools\"
    goto :tools_done
)
if /I "!TOOLS_NEW!"=="!TOOLS_CUR!" (
    call :log "      新版 tools 已在部署目录，无需替换"
    goto :tools_done
)
call :log "      替换 tools\（旧的改名为 tools.prev）..."
if exist "%TOOLS_BAK%\" rmdir /S /Q "%TOOLS_BAK%" >> "%LOG_FILE%" 2>&1
if exist "!TOOLS_CUR!\" (
    move "!TOOLS_CUR!" "!TOOLS_BAK!" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[ERROR] 旧 tools\ 改名失败（可能有文件被占用）"
        goto :rollback
    )
)
set "TOOLS_SWAPPED=1"
xcopy /E /I /Y /Q "%TOOLS_NEW%" "%TOOLS_CUR%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 复制新版 tools\ 失败"
    goto :rollback
)
:tools_done

REM ============================================================================
REM Step 4: 启动服务
REM ============================================================================
call :log "[4/5] 启动新版本服务..."
call :start_runtime
if errorlevel 1 (
    call :log "[ERROR] 启动服务失败"
    goto :rollback
)

REM ============================================================================
REM Step 5: 核对自报版本号（version 子命令）与 /api/health
REM ============================================================================
call :log "[5/5] 核对新版本自报版本号与 /api/health..."
set "NEW_VER="
"%EXE_CUR%" version > "%TMP_KV%" 2>&1
if errorlevel 1 (
    set /p NEW_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    call :log "[ERROR] 替换后执行 version 子命令失败: !NEW_VER!"
    goto :rollback
)
set /p NEW_VER=<"%TMP_KV%"
del /Q "%TMP_KV%" >nul 2>&1
if "!NEW_VER!"=="" (
    call :log "[ERROR] 无法读取新 exe 自报版本号"
    goto :rollback
)
call :log "新版本自报: !NEW_VER!"

call :wait_health
if errorlevel 1 (
    call :log "[ERROR] 健康检查失败: %HEALTH_URL%"
    goto :rollback
)

call :log "===================================================================="
call :log "[OK] 升级成功！旧版本: !OLD_VER! → 新版本: !NEW_VER!"
call :log "备份目录: %BAK_DIR%"
call :log "日志文件: %LOG_FILE%"
call :log "===================================================================="
exit /b 0

REM ============================================================================
REM 自动回滚（仅换回旧 exe 并重启，绝不覆盖/删除 logs/、data_dir 或 storage.root）
REM ============================================================================
:rollback
call :log "[WARN] 升级步骤失败，开始自动回滚旧版本..."
call :stop_runtime
if "%TOOLS_SWAPPED%"=="1" (
    if exist "!TOOLS_CUR!\" rmdir /S /Q "!TOOLS_CUR!" >> "!LOG_FILE!" 2>&1
    if exist "!TOOLS_BAK!\" move "!TOOLS_BAK!" "!TOOLS_CUR!" >> "!LOG_FILE!" 2>&1
    call :log "[ROLLBACK] 已换回旧版 tools\"
)
if exist "!EXE_BAK!" (
    copy /Y "!EXE_BAK!" "!EXE_CUR!" >> "!LOG_FILE!" 2>&1
    call :start_runtime
    call :wait_health
    if errorlevel 1 (
        call :log "[ERROR] 自动回滚后健康检查仍未通过，请人工核查日志: !LOG_FILE!"
        exit /b 1
    )
    set "RB_VER="
    "!EXE_CUR!" version > "%TMP_KV%" 2>&1
    set /p RB_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    call :log "[ROLLBACK] 已自动换回旧版本 (!RB_VER!) 并恢复服务；data_dir、logs/ 与存储目录未做任何删除。"
) else (
    call :log "[ERROR] 未找到旧版本备份 !EXE_BAK!，请人工核查日志: !LOG_FILE!"
)
exit /b 1

:fail_no_rollback
call :log "[ABORT] 升级未执行，原服务未受影响。日志: %LOG_FILE%"
exit /b 1

REM ============================================================================
REM 子程序：停止/启动/健康检查/日志
REM ============================================================================
:stop_runtime
if /I "%RUN_MODE%"=="process" (
    powershell -NoProfile -Command "$exe=$env:EXE_CUR; $procs=Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.Name -ieq 'version-relay.exe' -and $_.ExecutablePath -ieq $exe }; foreach($p in $procs){ Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue }; for($i=0;$i -lt 30;$i++){ $still=Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.Name -ieq 'version-relay.exe' -and $_.ExecutablePath -ieq $exe }; if(-not $still){ exit 0 }; Start-Sleep -Milliseconds 500 }; exit 1" >> "%LOG_FILE%" 2>&1
    exit /b !errorlevel!
)
if "%SVC_NAME%"=="" exit /b 1
sc query "%SVC_NAME%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[WARN] 服务 %SVC_NAME% 未注册或查询失败，跳过 sc stop。"
    exit /b 0
)
sc stop "%SVC_NAME%" >> "%LOG_FILE%" 2>&1
powershell -NoProfile -Command "$svc=$env:SVC_NAME; for($i=0;$i -lt 30;$i++){ $s=(Get-Service -Name $svc -ErrorAction SilentlyContinue).Status; if($s -eq 'Stopped'){ exit 0 }; Start-Sleep -Seconds 1 }; exit 1" >> "%LOG_FILE%" 2>&1
exit /b !errorlevel!

:start_runtime
if /I "%RUN_MODE%"=="process" (
    powershell -NoProfile -Command "$dq=[char]34; Start-Process -FilePath $env:EXE_CUR -ArgumentList @('serve','-config',($dq+$env:CFG_FILE+$dq)) -WorkingDirectory $env:BASE_DIR -WindowStyle Hidden" >> "%LOG_FILE%" 2>&1
    exit /b !errorlevel!
)
sc start "%SVC_NAME%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 exit /b 1
powershell -NoProfile -Command "$svc=$env:SVC_NAME; for($i=0;$i -lt 30;$i++){ $s=(Get-Service -Name $svc -ErrorAction SilentlyContinue).Status; if($s -eq 'Running'){ exit 0 }; Start-Sleep -Seconds 1 }; exit 1" >> "%LOG_FILE%" 2>&1
exit /b !errorlevel!

:wait_health
powershell -NoProfile -Command "$url=$env:HEALTH_URL; [System.Net.ServicePointManager]::ServerCertificateValidationCallback={$true}; $end=[DateTime]::UtcNow.AddSeconds(15); while([DateTime]::UtcNow -lt $end){ try{ $r=Invoke-WebRequest -UseBasicParsing -TimeoutSec 2 -Uri $url; if($r.StatusCode -eq 200){ Write-Output ('[HEALTH] HTTP 200 '+$url); exit 0 } } catch {}; Start-Sleep -Milliseconds 500 }; exit 1" >> "%LOG_FILE%" 2>&1
exit /b !errorlevel!

:log
if "%~1"=="" goto :log_blank
echo %~1
>> "%LOG_FILE%" echo %~1
goto :eof
:log_blank
echo.
>> "%LOG_FILE%" echo.
goto :eof
