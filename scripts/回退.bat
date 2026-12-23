@echo off
chcp 65001 >nul
setlocal enabledelayedexpansion

REM ============================================================================
REM VersionRelay 一键回退脚本（总体设计 v1.2 / 拍板 14 / 7z3hhbuv P1-2）
REM 原则：
REM   1. 从 version-relay.yaml 读取真实 data_dir 与 listen，检查版本用 version 子命令
REM   2. 动手前先打印将要执行的操作并要求人工确认
REM   3. 检测到升级后新增了审计日志或封版记录时，醒目提示并要求确认
REM   4. 动手前先按白名单另存一份“回退前现场快照”（pre-rollback-snapshot-*）
REM   5. 默认只换回旧 exe、保留当前数据目录；只有明确确认才按白名单恢复元数据
REM   6. 绝不覆盖或删除 logs/ 审计目录，绝不触碰 trash/、tmp/、diff/blobs/、pkgindex/、storage.root
REM 用法：
REM   回退.bat [可选:指定备份目录] [--yes] [--restore-meta]
REM ============================================================================

set "BASE_DIR=%~dp0"
if "%BASE_DIR:~-1%"=="\" set "BASE_DIR=%BASE_DIR:~0,-1%"

if "!VR_SERVICE_NAME!"=="" (set "SVC_NAME=VersionRelay") else (set "SVC_NAME=!VR_SERVICE_NAME!")
if "!VR_RUN_MODE!"=="" (set "RUN_MODE=service") else (set "RUN_MODE=!VR_RUN_MODE!")
if "!VR_CONFIG_FILE!"=="" (set "CFG_FILE=!BASE_DIR!\version-relay.yaml") else (set "CFG_FILE=!VR_CONFIG_FILE!")

set "EXE_CUR=%BASE_DIR%\version-relay.exe"
set "AUTO_YES=0"
set "RESTORE_META=0"
set "TARGET_BAK="

:parse_args
if "%~1"=="" goto :args_done
if /I "%~1"=="--yes" (
    set "AUTO_YES=1"
    shift
    goto :parse_args
)
if /I "%~1"=="--restore-meta" (
    set "RESTORE_META=1"
    shift
    goto :parse_args
)
if "!TARGET_BAK!"=="" (
    set "TARGET_BAK=%~1"
)
shift
goto :parse_args
:args_done

set "TMP_KV=%TEMP%\vr-rollback-kv-%RANDOM%-%RANDOM%.tmp"
powershell -NoProfile -Command "Write-Output ('TS='+(Get-Date -Format 'yyyyMMdd-HHmmss'))" > "%TMP_KV%"
for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
    if "%%A"=="TS" set "TS=%%B"
)
del /Q "%TMP_KV%" >nul 2>&1

set "LOG_FILE=%BASE_DIR%\rollback-%TS%.log"
set "SNAP_DIR=%BASE_DIR%\pre-rollback-snapshot-%TS%"

call :log "===================================================================="
call :log "VersionRelay 回退预检 (%TS%)"
call :log "安装目录: %BASE_DIR%"
call :log "运行模式: %RUN_MODE% (服务名: %SVC_NAME%)"
call :log "配置文件: %CFG_FILE%"
call :log "===================================================================="

if not exist "!CFG_FILE!" (
    call :log "[ERROR] 未找到配置文件: !CFG_FILE!"
    exit /b 1
)

REM 定位最近一份 upgrade-backup-*（或用户指定的备份目录）
if "!TARGET_BAK!"=="" (
    powershell -NoProfile -Command "$d=Get-ChildItem -LiteralPath $env:BASE_DIR -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -match '^upgrade-backup-\d{8}-\d{6}$' } | Sort-Object Name -Descending | Select-Object -First 1; if($d){ Write-Output ('TARGET_BAK='+$d.FullName) }" > "%TMP_KV%"
    for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
        if "%%A"=="TARGET_BAK" set "TARGET_BAK=%%B"
    )
    del /Q "%TMP_KV%" >nul 2>&1
)

set "BAK_EXE="
set "META_FILE="
if not "!TARGET_BAK!"=="" (
    if exist "!TARGET_BAK!\version-relay.exe" set "BAK_EXE=!TARGET_BAK!\version-relay.exe"
    if exist "!TARGET_BAK!\backup-meta.txt" set "META_FILE=!TARGET_BAK!\backup-meta.txt"
)
if "!BAK_EXE!"=="" (
    if exist "!BASE_DIR!\version-relay.exe.prev" (
        set "BAK_EXE=!BASE_DIR!\version-relay.exe.prev"
    )
)
if "!BAK_EXE!"=="" (
    call :log "[ERROR] 未找到可回退的旧版本 exe（无 upgrade-backup-* 且无 version-relay.exe.prev）。"
    exit /b 1
)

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
exit /b 1
:svc_owner_ok

set "CUR_VER=unknown"
if exist "!EXE_CUR!" (
    "!EXE_CUR!" version > "%TMP_KV%" 2>&1
    set "CUR_VER="
    set /p CUR_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    if "!CUR_VER!"=="" set "CUR_VER=unknown"
)

set "BAK_VER="
"%BAK_EXE%" version > "%TMP_KV%" 2>&1
if errorlevel 1 (
    set /p BAK_VER=<"%TMP_KV%"
    del /Q "%TMP_KV%" >nul 2>&1
    call :log "[ERROR] 备份旧 exe 无法执行 version 子命令，中止回退: !BAK_VER!"
    exit /b 1
)
set /p BAK_VER=<"%TMP_KV%"
del /Q "%TMP_KV%" >nul 2>&1

REM 检测升级后是否新增了审计日志或封版记录
set "HAS_NEW_AUDIT=0"
set "HAS_NEW_SEAL=0"
set "AUDIT_DETAIL=未检测到新增审计记录"
set "SEAL_DETAIL=未检测到新增封版记录"
powershell -NoProfile -Command "$dataDir=$env:DATA_DIR; $metaPath=$env:META_FILE; $m=@{}; if($metaPath -and (Test-Path -LiteralPath $metaPath)){ foreach($l in Get-Content -LiteralPath $metaPath -Encoding UTF8){ $kv=$l -split '=',2; if($kv.Count -eq 2){ $m[$kv[0].Trim()]=$kv[1].Trim() } } }; $bakEpoch=if($m['BACKUP_EPOCH']){[long]$m['BACKUP_EPOCH']}else{0}; $oldAC=if($m['AUDIT_COUNT']){[int]$m['AUDIT_COUNT']}else{0}; $oldAB=if($m['AUDIT_BYTES']){[long]$m['AUDIT_BYTES']}else{0}; $oldAL=if($m['AUDIT_LATEST_EPOCH']){[long]$m['AUDIT_LATEST_EPOCH']}else{0}; $oldSC=if($m['SEAL_COUNT']){[int]$m['SEAL_COUNT']}else{0}; $oldSL=if($m['SEAL_LATEST_EPOCH']){[long]$m['SEAL_LATEST_EPOCH']}else{0}; $curAC=0; $curAB=0; $curAL=0; $logsDir=Join-Path $dataDir 'logs'; if(Test-Path -LiteralPath $logsDir){ Get-ChildItem -LiteralPath $logsDir -Filter 'audit-*.jsonl' -File -ErrorAction SilentlyContinue | ForEach-Object { $curAC++; $curAB+=$_.Length; $ep=[DateTimeOffset]::new($_.LastWriteTimeUtc).ToUnixTimeSeconds(); if($ep -gt $curAL){$curAL=$ep} } }; $curSC=0; $curSL=0; $sealsDir=Join-Path $dataDir 'seals'; if(Test-Path -LiteralPath $sealsDir){ Get-ChildItem -LiteralPath $sealsDir -Recurse -File -ErrorAction SilentlyContinue | ForEach-Object { $curSC++; $ep=[DateTimeOffset]::new($_.LastWriteTimeUtc).ToUnixTimeSeconds(); if($ep -gt $curSL){$curSL=$ep} } }; $newA=($curAC -gt $oldAC) -or ($curAB -gt $oldAB) -or ($bakEpoch -gt 0 -and $curAL -gt $bakEpoch) -or ($curAL -gt $oldAL); $newS=($curSC -gt $oldSC) -or ($bakEpoch -gt 0 -and $curSL -gt $bakEpoch) -or ($curSL -gt $oldSL); $na='0'; if($newA){$na='1'}; $ns='0'; if($newS){$ns='1'}; Write-Output ('HAS_NEW_AUDIT='+$na); Write-Output ('HAS_NEW_SEAL='+$ns); Write-Output ('AUDIT_DETAIL=文件数 '+$oldAC+' 到 '+$curAC+'，字节 '+$oldAB+' 到 '+$curAB); Write-Output ('SEAL_DETAIL=封版文件数 '+$oldSC+' 到 '+$curSC)" > "%TMP_KV%"
for /f "usebackq tokens=1,* delims==" %%A in ("%TMP_KV%") do (
    if "%%A"=="HAS_NEW_AUDIT" set "HAS_NEW_AUDIT=%%B"
    if "%%A"=="HAS_NEW_SEAL" set "HAS_NEW_SEAL=%%B"
    if "%%A"=="AUDIT_DETAIL" set "AUDIT_DETAIL=%%B"
    if "%%A"=="SEAL_DETAIL" set "SEAL_DETAIL=%%B"
)
del /Q "%TMP_KV%" >nul 2>&1

REM 动手前向操作员清晰展示计划
call :log ""
call :log "【回退计划预览】"
call :log "  当前版本    : !CUR_VER!"
call :log "  回退目标    : !BAK_VER! (!BAK_EXE!)"
call :log "  备份目录    : %TARGET_BAK%"
call :log "  真实数据目录: %DATA_DIR%"
call :log "  回退前快照  : %SNAP_DIR%"
call :log "  审计检查    : !AUDIT_DETAIL!"
call :log "  封版检查    : !SEAL_DETAIL!"
call :log "  硬性保护    : 绝不覆盖或删除 logs/ 审计目录，绝不触碰 trash/、tmp/、diff/blobs/、pkgindex/、storage.root"

set "NEED_WARN=0"
if "!HAS_NEW_AUDIT!"=="1" set "NEED_WARN=1"
if "!HAS_NEW_SEAL!"=="1" set "NEED_WARN=1"
if "!NEED_WARN!"=="1" (
    call :log ""
    call :log "********************************************************************"
    call :log "  [*** 醒目警示：检测到升级后已产生新的审计或封版记录 ***]"
    call :log "  审计变化: !AUDIT_DETAIL!"
    call :log "  封版变化: !SEAL_DETAIL!"
    call :log "  建议：保持默认【仅换回旧版 exe】，完整保留升级后的审计与封版数据！"
    call :log "********************************************************************"
)

REM 人工确认（默认只换回旧 exe）
if "%AUTO_YES%"=="0" (
    call :log ""
    set "ANS_GO="
    set /p "ANS_GO=确认继续执行回退吗？（默认仅换回旧版 exe）[Y/N]: "
    if /I not "!ANS_GO!"=="Y" (
        call :log "[CANCEL] 操作员已取消回退，未做任何改动。"
        exit /b 2
    )
    if "%RESTORE_META%"=="0" (
        if exist "!TARGET_BAK!\data" (
            set "ANS_META="
            set /p "ANS_META=是否同时按白名单恢复升级前元数据（仍绝不覆盖 logs/；默认 N 只换回旧 exe）[y/N]: "
            if /I "!ANS_META!"=="Y" set "RESTORE_META=1"
        )
    )
) else (
    call :log "[INFO] 已传入 --yes，按命令行选项继续执行（RESTORE_META=%RESTORE_META%）。"
)

if "%RESTORE_META%"=="1" (
    call :log "[MODE] 回退模式: 换回旧版 exe + 白名单恢复升级前元数据（绝不覆盖/删除 logs/）"
) else (
    call :log "[MODE] 回退模式: 默认安全模式 — 仅换回旧版 exe，保留当前全部元数据与 logs/"
)

REM ============================================================================
REM Step 1: 先另存一份“回退前现场快照”（同样走白名单，排除大目录与 storage.root）
REM ============================================================================
call :log "[1/4] 另存回退前现场快照到 %SNAP_DIR%..."
mkdir "%SNAP_DIR%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 创建回退前现场快照目录失败: !SNAP_DIR!"
    exit /b 1
)
copy /Y "%CFG_FILE%" "%SNAP_DIR%\version-relay.yaml" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 回退前快照备份配置文件失败，中止回退（未停服务、未替换 exe）。"
    exit /b 1
)
if exist "!EXE_CUR!" (
    copy /Y "!EXE_CUR!" "!SNAP_DIR!\version-relay.exe" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[ERROR] 回退前快照备份当前 exe 失败，中止回退（未停服务、未替换 exe）。"
        exit /b 1
    )
)
mkdir "%SNAP_DIR%\data" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 创建回退前快照数据目录失败，中止回退。"
    exit /b 1
)
if exist "!DATA_DIR!" (
    for %%F in (users.json space.json api_tokens.json access-policy.json filemeta.json jfrog-targets.json jfrog-rechecks.json trash-index.json vr.db vr.db-wal) do (
        if exist "!DATA_DIR!\%%F" (
            copy /Y "!DATA_DIR!\%%F" "!SNAP_DIR!\data\%%F" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "[ERROR] 回退前快照备份文件失败: %%F，中止回退（未停服务、未替换 exe）。"
                exit /b 1
            )
        )
    )
    for %%D in (seals seal-archive jfrog-tasks jfrog-cli-home) do (
        if exist "!DATA_DIR!\%%D" (
            xcopy /E /I /Y /Q "!DATA_DIR!\%%D" "!SNAP_DIR!\data\%%D" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "[ERROR] 回退前快照备份目录失败: %%D\，中止回退（未停服务、未替换 exe）。"
                exit /b 1
            )
        )
    )
    if exist "!DATA_DIR!\diff" (
        mkdir "!SNAP_DIR!\data\diff" >> "!LOG_FILE!" 2>&1
        if errorlevel 1 (
            call :log "[ERROR] 创建回退前快照目录失败: diff\"
            exit /b 1
        )
        for %%F in (config.json state.json) do (
            if exist "!DATA_DIR!\diff\%%F" (
                copy /Y "!DATA_DIR!\diff\%%F" "!SNAP_DIR!\data\diff\%%F" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 回退前快照备份文件失败: diff\%%F，中止回退。"
                    exit /b 1
                )
            )
        )
        for %%D in (snapshots reports) do (
            if exist "!DATA_DIR!\diff\%%D" (
                xcopy /E /I /Y /Q "!DATA_DIR!\diff\%%D" "!SNAP_DIR!\data\diff\%%D" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 回退前快照备份目录失败: diff\%%D\，中止回退。"
                    exit /b 1
                )
            )
        )
    )
)
call :log "[1/4] 回退前现场快照已保存。"

REM ============================================================================
REM Step 2: 停止服务
REM ============================================================================
call :log "[2/4] 停止服务..."
call :stop_runtime
if errorlevel 1 (
    call :log "[ERROR] 停止服务失败，回退中止。"
    exit /b 1
)

REM ============================================================================
REM Step 2.5（rc5 §12.4）：比对数据库 vr.db 导出为旧版 diff\state.json
REM   服务已停，用当前（新版）exe 的 export-legacy 导出；成功后把 vr.db 改名留存
REM   （不删除），这样以后再升级会从 state.json 重新迁移，不会丢掉旧版运行期间的比对数据。
REM   导出失败：用 migrate-backup-* 里升级前的 state.json，并醒目提示。
REM ============================================================================
if exist "!DATA_DIR!\vr.db" (
    call :log "[2.5/4] 检测到比对数据库 vr.db，导出为旧版 diff\state.json ..."
    "!EXE_CUR!" export-legacy -config "!CFG_FILE!" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        set "MIG_BAK="
        for /f "delims=" %%B in ('dir /b /ad /o-n "!DATA_DIR!\migrate-backup-*" 2^>nul') do if not defined MIG_BAK set "MIG_BAK=%%B"
        call :log "********************************************************************"
        call :log "  [*** 醒目警示：vr.db 导出失败 ***]"
        if defined MIG_BAK (
            copy /Y "!DATA_DIR!\!MIG_BAK!\state.json" "!DATA_DIR!\diff\state.json" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "  [ERROR] 用升级前备份恢复 state.json 也失败，回退中止（旧 exe 尚未换回）。"
                call :log "********************************************************************"
                exit /b 1
            )
            attrib -R "!DATA_DIR!\diff\state.json" >> "!LOG_FILE!" 2>&1
            call :log "  已改用升级前备份 !MIG_BAK!\state.json。"
        ) else (
            call :log "  没有找到 migrate-backup-* 升级前备份，旧版将看不到比对快照列表。"
        )
        call :log "  升级后新增的比对数据将丢失（文件与封版不受影响）。"
        call :log "********************************************************************"
    ) else (
        call :log "      vr.db 已导出为 diff\state.json。"
    )
    REM 改名结果逐个核对：被杀毒/备份等进程占用时 ren 会失败，必须中止，
    REM 否则以后再升级会打开回退前的旧 vr.db，丢掉旧版运行期间的比对数据。
    set "REN_FAIL="
    for %%S in ("" "-wal" "-shm") do (
        if exist "!DATA_DIR!\vr.db%%~S" (
            ren "!DATA_DIR!\vr.db%%~S" "vr.db%%~S.rolled-back-%TS%" >> "!LOG_FILE!" 2>&1
            if exist "!DATA_DIR!\vr.db%%~S" set "REN_FAIL=1"
        )
    )
    if defined REN_FAIL (
        REM 把已改名的改回原名，现场保持回退前的样子
        for %%S in ("" "-wal" "-shm") do (
            if exist "!DATA_DIR!\vr.db%%~S.rolled-back-%TS%" if not exist "!DATA_DIR!\vr.db%%~S" ren "!DATA_DIR!\vr.db%%~S.rolled-back-%TS%" "vr.db%%~S" >> "!LOG_FILE!" 2>&1
        )
        call :log "********************************************************************"
        call :log "  [ERROR] vr.db 改名留存失败（文件被其他进程占用，如杀毒或备份软件），回退中止。"
        call :log "  旧 exe 尚未换回；vr.db 保持原名未删除。正在重新启动当前版本服务..."
        call :log "  处理：关闭占用 vr.db 的程序（或重启电脑）后，重新运行 回退.bat。"
        call :log "********************************************************************"
        call :start_runtime
        if errorlevel 1 (
            call :log "  [ERROR] 当前版本服务也没能启动，请查看日志: !LOG_FILE!"
        ) else (
            call :wait_health
        )
        exit /b 1
    )
    call :log "      vr.db 已改名留存为 vr.db.rolled-back-%TS%（未删除）。"
)

REM ============================================================================
REM Step 3: 换回旧版 exe（及仅在明确确认时按白名单恢复元数据，绝不动 logs/）
REM ============================================================================
call :log "[3/4] 换回旧版 exe..."
copy /Y "%BAK_EXE%" "%EXE_CUR%" >> "%LOG_FILE%" 2>&1
if errorlevel 1 (
    call :log "[ERROR] 恢复旧版 exe 失败！"
    exit /b 1
)
REM rc6: 随包 tools\ 一起换回（升级备份里的 tools，其次 tools.prev）；
REM 旧版本没有 tools 时保留现有的（旧 exe 不读它）。当前 tools 先存进回退前快照。
set "TOOLS_SRC="
if not "%TARGET_BAK%"=="" if exist "%TARGET_BAK%\tools\" set "TOOLS_SRC=%TARGET_BAK%\tools"
if "%TOOLS_SRC%"=="" if exist "%BASE_DIR%\tools.prev\" set "TOOLS_SRC=%BASE_DIR%\tools.prev"
if "%TOOLS_SRC%"=="" goto :tools_restored
call :log "      换回旧版 tools\（来源 %TOOLS_SRC%）..."
if exist "!BASE_DIR!\tools\" (
    xcopy /E /I /Y /Q "!BASE_DIR!\tools" "!SNAP_DIR!\tools" >> "!LOG_FILE!" 2>&1
    if errorlevel 1 (
        call :log "[WARN] 当前 tools\ 存入快照失败，保留现有 tools\ 不替换"
        goto :tools_restored
    )
    rmdir /S /Q "!BASE_DIR!\tools" >> "!LOG_FILE!" 2>&1
)
xcopy /E /I /Y /Q "%TOOLS_SRC%" "%BASE_DIR%\tools" >> "%LOG_FILE%" 2>&1
if errorlevel 1 call :log "[WARN] 换回旧版 tools\ 失败，当前 tools\ 已存于 %SNAP_DIR%\tools"
:tools_restored

if "%RESTORE_META%"=="1" (
    if exist "!TARGET_BAK!\version-relay.yaml" (
        copy /Y "!TARGET_BAK!\version-relay.yaml" "!CFG_FILE!" >> "!LOG_FILE!" 2>&1
        if errorlevel 1 (
            call :log "[ERROR] 恢复配置文件失败: version-relay.yaml"
            exit /b 1
        )
        call :log "      + 恢复配置文件: version-relay.yaml"
    )
    if exist "!TARGET_BAK!\data" (
        if not exist "!DATA_DIR!" (
            mkdir "!DATA_DIR!" >> "!LOG_FILE!" 2>&1
            if errorlevel 1 (
                call :log "[ERROR] 创建数据目录失败: !DATA_DIR!"
                exit /b 1
            )
        )
        for %%F in (users.json space.json api_tokens.json access-policy.json filemeta.json jfrog-targets.json jfrog-rechecks.json trash-index.json) do (
            if exist "!TARGET_BAK!\data\%%F" (
                copy /Y "!TARGET_BAK!\data\%%F" "!DATA_DIR!\%%F" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 恢复白名单文件失败: %%F"
                    exit /b 1
                )
                call :log "      + 恢复元数据文件: %%F"
            )
        )
        for %%D in (seals seal-archive jfrog-tasks jfrog-cli-home) do (
            if exist "!TARGET_BAK!\data\%%D" (
                xcopy /E /I /Y /Q "!TARGET_BAK!\data\%%D" "!DATA_DIR!\%%D" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 恢复白名单目录失败: %%D\"
                    exit /b 1
                )
                call :log "      + 恢复元数据目录: %%D\"
            )
        )
        if exist "!TARGET_BAK!\data\diff" (
            if not exist "!DATA_DIR!\diff" (
                mkdir "!DATA_DIR!\diff" >> "!LOG_FILE!" 2>&1
                if errorlevel 1 (
                    call :log "[ERROR] 创建快照目录失败: !DATA_DIR!\diff"
                    exit /b 1
                )
            )
            for %%F in (config.json state.json) do (
                if exist "!TARGET_BAK!\data\diff\%%F" (
                    copy /Y "!TARGET_BAK!\data\diff\%%F" "!DATA_DIR!\diff\%%F" >> "!LOG_FILE!" 2>&1
                    if errorlevel 1 (
                        call :log "[ERROR] 恢复白名单快照文件失败: diff\%%F"
                        exit /b 1
                    )
                    call :log "      + 恢复快照文件: diff\%%F"
                )
            )
            for %%D in (snapshots reports) do (
                if exist "!TARGET_BAK!\data\diff\%%D" (
                    xcopy /E /I /Y /Q "!TARGET_BAK!\data\diff\%%D" "!DATA_DIR!\diff\%%D" >> "!LOG_FILE!" 2>&1
                    if errorlevel 1 (
                        call :log "[ERROR] 恢复白名单快照目录失败: diff\%%D\"
                        exit /b 1
                    )
                    call :log "      + 恢复快照目录: diff\%%D\"
                )
            )
        )
        call :log "      [PROTECT] logs/ 审计目录未做任何覆盖或删除。"
    )
)

REM ============================================================================
REM Step 4: 启动旧版服务并核对 version 与 /api/health
REM ============================================================================
call :log "[4/4] 启动回退后的服务并校验 version 与 /api/health..."
call :start_runtime
if errorlevel 1 (
    call :log "[ERROR] 启动回退后的服务失败，请查看日志: !LOG_FILE!"
    exit /b 1
)

set "FINAL_VER="
"%EXE_CUR%" version > "%TMP_KV%" 2>&1
set /p FINAL_VER=<"%TMP_KV%"
del /Q "%TMP_KV%" >nul 2>&1
call :log "回退后版本自报: !FINAL_VER!"

call :wait_health
if errorlevel 1 (
    call :log "[ERROR] 回退后健康检查未通过: %HEALTH_URL%"
    exit /b 1
)

call :log "===================================================================="
call :log "[OK] 回退成功！当前运行版本: !FINAL_VER!"
call :log "回退前现场快照: %SNAP_DIR%"
call :log "日志文件: %LOG_FILE%"
call :log "===================================================================="
exit /b 0

REM ============================================================================
REM 子程序：停止/启动/健康检查/日志
REM ============================================================================
:stop_runtime
if /I "%RUN_MODE%"=="process" (
    powershell -NoProfile -Command "$exe=$env:EXE_CUR; $procs=Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.Name -ieq 'version-relay.exe' -and $_.ExecutablePath -ieq $exe }; foreach($p in $procs){ Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue }; for($i=0;$i -lt 30;$i++){ $still=Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.Name -ieq 'version-relay.exe' -and $_.ExecutablePath -ieq $exe }; if(-not $still){ exit 0 }; Start-Sleep -Milliseconds 500 }; exit 1" >> "%LOG_FILE%" 2>&1
    exit /b !errorlevel!
)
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
