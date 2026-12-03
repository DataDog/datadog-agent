# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.

param([int]$RootProcessId)

# Capture descendants before taskkill: stopping the sleeper can make its cmd.exe
# parents exit before taskkill reaches them, producing a nonzero exit code.
$processes = @(Get-CimInstance Win32_Process -ErrorAction Stop)
$processIds = @($RootProcessId)
for ($i = 0; $i -lt $processIds.Count; $i++) {
    $parentProcessId = $processIds[$i]
    foreach ($process in $processes) {
        if ($process.ParentProcessId -eq $parentProcessId -and $processIds -notcontains $process.ProcessId) {
            $processIds += $process.ProcessId
        }
    }
}

taskkill /PID $RootProcessId /T /F

# Accept an already-exited process only after checking the whole captured tree.
# CIM query failures and surviving processes must still fail cleanup.
$remaining = @(Get-CimInstance Win32_Process -ErrorAction Stop | Where-Object { $processIds -contains $_.ProcessId })
if ($remaining.Count -gt 0) {
    throw "Test processes survived cleanup: $($remaining.ProcessId -join ', ')"
}
$global:LASTEXITCODE = 0
