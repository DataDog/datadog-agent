# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.

param([int]$RootProcessId)

# Capture descendants before taskkill: stopping the sleeper can make its cmd.exe
# parents exit before taskkill reaches them, producing a nonzero exit code.
$processes = @(Get-CimInstance Win32_Process -ErrorAction Stop)
$processTree = @($processes | Where-Object { $_.ProcessId -eq $RootProcessId })
if ($processTree.Count -eq 0) {
    $global:LASTEXITCODE = 0
    return
}
$creationTimes = @{}
$creationTimes[$processTree[0].ProcessId] = $processTree[0].CreationDate
for ($i = 0; $i -lt $processTree.Count; $i++) {
    $parentProcess = $processTree[$i]
    foreach ($process in $processes) {
        # ParentProcessId can refer to an earlier process that used the same PID.
        if ($process.ParentProcessId -eq $parentProcess.ProcessId -and
            $process.CreationDate -ge $parentProcess.CreationDate -and
            -not $creationTimes.ContainsKey($process.ProcessId)) {
            $processTree += $process
            $creationTimes[$process.ProcessId] = $process.CreationDate
        }
    }
}

taskkill /PID $RootProcessId /T /F

# Accept an already-exited process only after checking the whole captured tree.
# CIM query failures and surviving processes must still fail cleanup.
$remaining = @(Get-CimInstance Win32_Process -ErrorAction Stop | Where-Object {
    # A PID reused after taskkill identifies a different process.
    $creationTimes.ContainsKey($_.ProcessId) -and $creationTimes[$_.ProcessId] -eq $_.CreationDate
})
if ($remaining.Count -gt 0) {
    throw "Test processes survived cleanup: $($remaining.ProcessId -join ', ')"
}
$global:LASTEXITCODE = 0
