@echo off
rem Double-click this file to build and install LanLink on Windows.
rem It runs scripts\setup.ps1; nothing needs to be installed first.
cd /d "%~dp0"
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0scripts\setup.ps1" %*
echo.
pause
