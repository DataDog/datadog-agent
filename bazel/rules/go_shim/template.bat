@echo off

set "GOROOT=%cd%\{{goroot}}"
set "GOTOOLCHAIN=local"
set "PATH=%cd%\{{go_dir}};%PATH%"
set "tool=%cd%\{{tool}}"
if not defined RUNFILES_DIR for %%d in ("%cd%\..") do set "RUNFILES_DIR=%%~fd"

cd /d "%BUILD_WORKING_DIRECTORY%" || exit /b
"%tool%" %*
