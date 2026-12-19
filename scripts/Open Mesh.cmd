@echo off
cd /d "%~dp0"
"%~dp0mesh.exe" portal -open-browser
if errorlevel 1 pause
