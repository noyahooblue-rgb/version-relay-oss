@echo off
rem VersionRelay - remove the Windows service registration (plan 8.4).
rem Run AS ADMINISTRATOR. This deletes ONLY the service registration:
rem config, data directory, storage root and JFrog CLI config are
rem NOT touched. See the operations manual before deleting any data.
"%~dp0version-relay.exe" uninstall-service %*
if errorlevel 1 (
  echo.
  echo uninstall-service failed - see the messages above.
  pause
)
