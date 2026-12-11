:; exec bazel/tools/workspace-status.sh #
@echo off
rem Polyglot sh/cmd.exe shim: https://github.com/bazelbuild/bazel/issues/5958
C:\tools\msys64\usr\bin\bash.exe bazel/tools/workspace-status.sh
