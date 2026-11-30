# Compare complete Windows Installer and Uninstall registry trees against load-verified saves.
# Run only on a disposable Windows VM: cleanup temporarily unregisters the installed MSI.
param(
    [Parameter(Mandatory=$true)][ValidateSet('Save','Changed','Compare')][string]$Mode,
    [Parameter(Mandatory=$true)][string]$Directory
)
$ErrorActionPreference = 'Stop'
$keys = [ordered]@{
    'classes-installer' = 'HKLM\SOFTWARE\Classes\Installer'
    'currentversion-installer' = 'HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Installer'
    'uninstall' = 'HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall'
    'wow-uninstall' = 'HKLM\SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall'
}
if ($Mode -eq 'Save') { New-Item -ItemType Directory -Force -Path $Directory | Out-Null }
$changed = 0
foreach ($name in $keys.Keys) {
    $snapshot = Join-Path $Directory "$name.hiv"
    if ($Mode -eq 'Save') {
        & reg.exe save $keys[$name] $snapshot /y | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "reg save failed: $name ($LASTEXITCODE)" }
    }
    & reg.exe load 'HKLM\DDMSIRecoveryE2E' $snapshot | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "reg load failed: $name ($LASTEXITCODE)" }
    try {
        if ($Mode -ne 'Save') {
            $diff = & reg.exe compare 'HKLM\DDMSIRecoveryE2E' $keys[$name] /s 2>&1
            $exit = $LASTEXITCODE
            # reg compare returns 2 for differences, 1 for an execution error.
            if ($exit -eq 2) {
                $changed++
                if ($Mode -eq 'Compare') { throw "$name differs from saved registry: $($diff | Select-Object -First 12)" }
            } elseif ($exit -ne 0) { throw "reg compare failed: $name ($exit): $diff" }
        }
    } finally {
        & reg.exe unload 'HKLM\DDMSIRecoveryE2E' | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "reg unload failed: $name ($LASTEXITCODE)" }
    }
}
if ($Mode -eq 'Changed' -and $changed -lt 3) {
    throw "cleanup changed only $changed of the four saved trees; expected product registration removal"
}
Write-Output "$Mode passed; $changed changed trees"
