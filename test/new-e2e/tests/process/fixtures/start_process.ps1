# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2016-present Datadog, Inc.

param([Parameter(Mandatory)][string]$CommandLine)

$created = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine = $CommandLine}
if ($created.ReturnValue -ne 0) {
    throw "Win32_Process.Create failed: $($created.ReturnValue)"
}
$process = Get-CimInstance Win32_Process -Filter "ProcessId=$($created.ProcessId)" -ErrorAction Stop
if ($null -eq $process -or $null -eq $process.CreationDate) {
    throw 'New test process exited before its identity could be captured'
}
[pscustomobject]@{
    ProcessId = $process.ProcessId
    CommandLine = $process.CommandLine
    CreationTimeTicks = $process.CreationDate.ToUniversalTime().Ticks
} | ConvertTo-Json -Compress
