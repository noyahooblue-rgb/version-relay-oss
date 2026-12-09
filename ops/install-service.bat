@echo off
rem VersionRelay - register the Windows service (plan 8.4).
rem Place this file next to version-relay.exe and run it AS ADMINISTRATOR.
rem It calls: version-relay.exe install-service
rem Extra arguments pass through, e.g.:
rem   install-service.bat -account .\VersionRelaySvc -no-autostart
rem   install-service.bat -no-start
"%~dp0version-relay.exe" install-service %*
if errorlevel 1 (
  echo.
  echo install-service failed - see the messages above.
  pause
)
