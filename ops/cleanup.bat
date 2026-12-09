@echo off
rem VersionRelay - old version cleanup (plan 8.6).
rem DEFAULT IS A DRY-RUN: it only lists candidate version folders.
rem Real execution needs the -confirm flag and a typed confirmation,
rem and even then folders are moved to the trash area, never deleted.
rem Examples:
rem   cleanup.bat                (dry-run with config defaults)
rem   cleanup.bat -days 90 -keep 5
rem   cleanup.bat -confirm
"%~dp0version-relay.exe" cleanup %*
if errorlevel 1 pause
