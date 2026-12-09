@echo off
rem VersionRelay - firewall helper (plan 8.5). Run AS ADMINISTRATOR,
rem explicitly - the service installer never changes the firewall.
rem
rem Usage:
rem   firewall.bat add [port] [remote-range]
rem   firewall.bat remove [port]
rem
rem [port] defaults to 8080. [remote-range] defaults to localsubnet;
rem replace it with the intranet CIDR that should reach the service,
rem e.g.:  firewall.bat add 8080 192.0.2.0/24
rem Downloads are login-free, so this source-range limit is the main
rem network-side guard for the read side - do not open it to any.
setlocal
set ACTION=%~1
set PORT=%~2
if "%PORT%"=="" set PORT=8080
set RANGE=%~3
if "%RANGE%"=="" set RANGE=localsubnet

if /I "%ACTION%"=="add" goto add
if /I "%ACTION%"=="remove" goto remove
echo Usage: firewall.bat add [port] [remote-range] ^| firewall.bat remove [port]
exit /b 2

:add
netsh advfirewall firewall add rule name="VersionRelay %PORT%" dir=in action=allow protocol=TCP localport=%PORT% remoteip=%RANGE%
if errorlevel 1 (echo Failed to add the rule - run as administrator. & exit /b 1)
echo Rule "VersionRelay %PORT%" added: TCP %PORT% inbound from %RANGE%.
exit /b 0

:remove
netsh advfirewall firewall delete rule name="VersionRelay %PORT%"
if errorlevel 1 (echo Failed to delete the rule - run as administrator. & exit /b 1)
echo Rule "VersionRelay %PORT%" removed.
exit /b 0
