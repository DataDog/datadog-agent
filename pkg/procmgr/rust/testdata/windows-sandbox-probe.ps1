# Checks effective kernel mitigations and native service-control permissions.
# Opens W32Time with start/stop rights without changing its state.
param(
    [Parameter(Mandatory)] [string] $OutputPath,
    [switch] $ChildProbe
)
$ErrorActionPreference = 'Stop'

try {
    Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;

public static class SandboxProbe {
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool GetProcessMitigationPolicy(IntPtr process, int policy, out uint flags, UIntPtr size);
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool QueryInformationJobObject(IntPtr job, int informationClass, out uint limits, uint size, IntPtr returned);
    [DllImport("advapi32.dll", SetLastError = true, CharSet = CharSet.Unicode, ExactSpelling = true)]
    static extern IntPtr OpenSCManagerW(string machine, string database, uint access);
    [DllImport("advapi32.dll", SetLastError = true, CharSet = CharSet.Unicode, ExactSpelling = true)]
    static extern IntPtr OpenServiceW(IntPtr manager, string name, uint access);
    [DllImport("advapi32.dll")]
    static extern bool CloseServiceHandle(IntPtr service);

    public static uint Win32kFlags() {
        uint flags;
        // ProcessSystemCallDisablePolicy = 4.
        if (!GetProcessMitigationPolicy(new IntPtr(-1), 4, out flags, new UIntPtr(4))) {
            throw new Win32Exception();
        }
        return flags;
    }

    public static uint UILimits() {
        uint limits;
        // JobObjectBasicUIRestrictions = 4. A null handle queries this process's job.
        if (!QueryInformationJobObject(IntPtr.Zero, 4, out limits, 4, IntPtr.Zero)) {
            throw new Win32Exception();
        }
        return limits;
    }

    public static void CheckServiceControl() {
        IntPtr manager = OpenSCManagerW(null, null, 1); // SC_MANAGER_CONNECT
        if (manager == IntPtr.Zero) { throw new Win32Exception(); }
        try {
            // SERVICE_QUERY_STATUS | SERVICE_START | SERVICE_STOP
            IntPtr service = OpenServiceW(manager, "W32Time", 0x34);
            if (service == IntPtr.Zero) { throw new Win32Exception(); }
            CloseServiceHandle(service);
        } finally {
            CloseServiceHandle(manager);
        }
    }
}
'@
    $flags = [SandboxProbe]::Win32kFlags()
    $limits = [SandboxProbe]::UILimits()
    if (($flags -band 1) -ne 1) { throw "Win32k system calls remain enabled: $flags" }
    if (($limits -band 255) -ne 255) { throw "UI restrictions are missing: $limits" }
    [SandboxProbe]::CheckServiceControl()
    $service = Microsoft.PowerShell.Management\Get-Service -Name W32Time -ErrorAction Stop
    if ($service.Name -ne 'W32Time') { throw 'Native PowerShell service control failed' }
    if (-not $ChildProbe) {
        $childOutput = $OutputPath + '.child'
        & (Join-Path $PSHOME 'powershell.exe') -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $PSCommandPath -OutputPath $childOutput -ChildProbe
        if ($LASTEXITCODE -ne 0) {
            $details = if (Test-Path -LiteralPath $childOutput) { Get-Content -LiteralPath $childOutput -Raw -Encoding UTF8 } else { 'No child probe output' }
            throw "Child process did not retain the sandbox restrictions: $details"
        }
    }
    "Win32kFlags=$flags UILimits=$limits ServiceControl=available" | Set-Content -LiteralPath $OutputPath -Encoding UTF8
} catch {
    ($_ | Out-String) | Set-Content -LiteralPath $OutputPath -Encoding UTF8
    exit 1
}
