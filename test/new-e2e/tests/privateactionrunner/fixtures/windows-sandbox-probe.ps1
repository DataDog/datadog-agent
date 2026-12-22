# Checks API availability, or the effective Win32k policy of a running executor.
param(
    [int] $ProcessId = 0,
    [string] $ProcmgrCLI = '',
    [string] $ExecutorProcess = ''
)
$ErrorActionPreference = 'Stop'

Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;

public static class ParSandboxProbe {
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Unicode, ExactSpelling = true)]
    static extern IntPtr LoadLibraryExW(string name, IntPtr file, uint flags);
    [DllImport("kernel32.dll", SetLastError = true, CharSet = CharSet.Ansi, ExactSpelling = true)]
    static extern IntPtr GetProcAddress(IntPtr module, string name);
    [DllImport("kernel32.dll")]
    static extern bool FreeLibrary(IntPtr module);
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern IntPtr OpenProcess(uint access, bool inherit, int processId);
    [DllImport("kernel32.dll", SetLastError = true)]
    static extern bool GetProcessMitigationPolicy(IntPtr process, int policy, out uint flags, UIntPtr size);
    [DllImport("kernel32.dll")]
    static extern bool CloseHandle(IntPtr handle);

    public static bool Available() {
        IntPtr module = LoadLibraryExW("processmodel.dll", IntPtr.Zero, 0x800);
        if (module == IntPtr.Zero) { return false; }
        try {
            return GetProcAddress(module, "Experimental_CreateProcessInSandbox") != IntPtr.Zero;
        } finally {
            FreeLibrary(module);
        }
    }

    public static bool Win32kDisabled(int processId) {
        IntPtr process = OpenProcess(0x400, false, processId); // PROCESS_QUERY_INFORMATION
        if (process == IntPtr.Zero) { throw new Win32Exception(); }
        try {
            uint flags;
            if (!GetProcessMitigationPolicy(process, 4, out flags, new UIntPtr(4))) {
                throw new Win32Exception();
            }
            return (flags & 1) != 0;
        } finally {
            CloseHandle(process);
        }
    }
}
'@

$result = @{ available = [ParSandboxProbe]::Available() }
if ($ProcmgrCLI) {
    # Compile the native probe before starting the executor: the suite gives it
    # a short idle timeout, and Add-Type can exceed that on a cold host.
    $managed = & $ProcmgrCLI describe --json $ExecutorProcess | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0) { throw 'Could not describe executor' }
    if ($managed.pid -le 0) {
        & $ProcmgrCLI start $ExecutorProcess | Out-Null
        if ($LASTEXITCODE -ne 0) { throw 'Could not start sandboxed executor' }
        $managed = & $ProcmgrCLI describe --json $ExecutorProcess | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0) { throw 'Could not describe started executor' }
    }
    $ProcessId = $managed.pid
    if ($ProcessId -le 0) { throw 'Sandboxed executor has no process ID' }
}
if ($ProcessId -gt 0) {
    $result.win32kDisabled = [ParSandboxProbe]::Win32kDisabled($ProcessId)
}
$result | ConvertTo-Json -Compress
