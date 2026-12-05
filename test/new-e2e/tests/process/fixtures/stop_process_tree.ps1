# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.

param(
    [Parameter(Mandatory)][uint32]$RootProcessId,
    [Parameter(Mandatory)][long]$RootCreationTimeTicks
)

# Capture descendants before taskkill: stopping the sleeper can make its cmd.exe
# parents exit before taskkill reaches them, producing a nonzero exit code.
$processes = @(Get-CimInstance Win32_Process -ErrorAction Stop)
$snapshotById = @{}
foreach ($process in $processes) {
    $snapshotById[$process.ProcessId] = $process
}
$processTree = @([pscustomobject]@{ProcessId = $RootProcessId; CreationTimeTicks = $RootCreationTimeTicks})
$creationTimes = @{}
$creationTimes[$RootProcessId] = $RootCreationTimeTicks
for ($i = 0; $i -lt $processTree.Count; $i++) {
    $parentProcess = $processTree[$i]
    $nextCreationTime = $null
    $currentParent = $snapshotById[$parentProcess.ProcessId]
    if ($null -ne $currentParent -and $currentParent.CreationDate.ToUniversalTime().Ticks -gt $parentProcess.CreationTimeTicks) {
        $nextCreationTime = $currentParent.CreationDate.ToUniversalTime().Ticks
    }
    foreach ($process in $processes) {
        if ($process.ParentProcessId -ne $parentProcess.ProcessId -or $creationTimes.ContainsKey($process.ProcessId)) {
            continue
        }
        $createdAt = $process.CreationDate.ToUniversalTime().Ticks
        # ParentProcessId can refer to an earlier process that used the same PID.
        # A replacement parent's children also belong to a different generation.
        if ($createdAt -ge $parentProcess.CreationTimeTicks -and
            ($null -eq $nextCreationTime -or $createdAt -lt $nextCreationTime)) {
            $processTree += [pscustomobject]@{ProcessId = $process.ProcessId; CreationTimeTicks = $createdAt}
            $creationTimes[$process.ProcessId] = $createdAt
        }
    }
}

# Stop captured descendants before their parents, including orphaned children.
# Recheck identities so a replacement process is not targeted by PID alone.
for ($i = $processTree.Count - 1; $i -ge 0; $i--) {
    $captured = $processTree[$i]
    $current = Get-CimInstance Win32_Process -Filter "ProcessId=$($captured.ProcessId)" -ErrorAction Stop
    if ($null -ne $current -and $current.CreationDate.ToUniversalTime().Ticks -eq $captured.CreationTimeTicks) {
        taskkill /PID $captured.ProcessId /F
    }
}

# Accept an already-exited process only after checking the whole captured tree.
# CIM query failures and surviving processes must still fail cleanup.
$remaining = @(Get-CimInstance Win32_Process -ErrorAction Stop | Where-Object {
    # A PID reused after taskkill identifies a different process.
    $creationTimes.ContainsKey($_.ProcessId) -and $creationTimes[$_.ProcessId] -eq $_.CreationDate.ToUniversalTime().Ticks
})
if ($remaining.Count -gt 0) {
    throw "Test processes survived cleanup: $($remaining.ProcessId -join ', ')"
}
$global:LASTEXITCODE = 0
