@echo off
rem Builds Mind-wire from PowerShell or cmd: runs build.sh with Git Bash.  Usage: build   or   build plain
setlocal
set "SH=%ProgramFiles%\Git\bin\bash.exe"
if not exist "%SH%" set "SH=%ProgramFiles(x86)%\Git\bin\bash.exe"
if not exist "%SH%" (echo Git Bash was not found. Install Git for Windows. & exit /b 1)
cd /d "%~dp0"
"%SH%" build.sh %*
