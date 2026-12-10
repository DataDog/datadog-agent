@echo off

set "PATH=%cd%\{{go_dir}};%PATH%"
set "tool=%cd%\{{tool}}"

cd /d "%BUILD_WORKING_DIRECTORY%" || exit /b
"%tool%" %*
