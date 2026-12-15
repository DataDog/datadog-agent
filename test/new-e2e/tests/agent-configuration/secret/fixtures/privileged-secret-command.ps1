param([string]$Directory, [string]$AgentPath, [string]$ConfigPath, [switch]$Run, [switch]$Cleanup)
$ErrorActionPreference = 'Stop'
$taskName = 'dd-e2e-privileged-secrets'

if ($Cleanup) {
    $task = Get-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue
    if ($task) {
        if ($task.State -eq 'Running') { Stop-ScheduledTask -InputObject $task }
        Unregister-ScheduledTask -InputObject $task -Confirm:$false
    }
    return
}

if (-not $Run) {
    $arguments = '-NoProfile -ExecutionPolicy Bypass -File "{0}" -Directory "{1}" -AgentPath "{2}" -ConfigPath "{3}" -Run' -f $PSCommandPath, $Directory, $AgentPath, $ConfigPath
    $action = New-ScheduledTaskAction -Execute "$env:WINDIR\System32\WindowsPowerShell\v1.0\powershell.exe" -Argument $arguments
    $principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Minutes 1)
    Register-ScheduledTask -TaskName $taskName -Action $action -Principal $principal -Settings $settings -Force | Out-Null
    Start-ScheduledTask -TaskName $taskName
    return
}

$result = @{
    caller_sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    agent_pid = 0
    exit_code = -1
    error = ''
}
$process = $null
$stdout = $null
$stderr = $null
try {
    # configcheck enables core.WithSecrets(), so this process resolves the
    # extra file before it can fetch configuration from the running Agent.
    # Keep the normal main path so the CLI uses the service's IPC credentials.
    $arguments = 'configcheck --json -c "{0}" -E "{1}"' -f $ConfigPath, (Join-Path $Directory 'datadog.yaml')
    $process = New-Object Diagnostics.Process
    $process.StartInfo.FileName = $AgentPath
    $process.StartInfo.Arguments = $arguments
    $process.StartInfo.UseShellExecute = $false
    $process.StartInfo.RedirectStandardOutput = $true
    $process.StartInfo.RedirectStandardError = $true
    $process.Start() | Out-Null
    $result.agent_pid = $process.Id
    $stdout = $process.StandardOutput.ReadToEndAsync()
    $stderr = $process.StandardError.ReadToEndAsync()
    if (-not $process.WaitForExit(45000)) { throw 'Privileged Agent command timed out' }
    $result.exit_code = $process.ExitCode
} catch {
    $result.error = $_.Exception.Message
} finally {
    if ($process -and $result.agent_pid -ne 0) {
        if (-not $process.HasExited) {
            $process.Kill()
            $process.WaitForExit()
        }
        [IO.File]::WriteAllText((Join-Path $Directory 'stdout.txt'), $stdout.GetAwaiter().GetResult())
        [IO.File]::WriteAllText((Join-Path $Directory 'stderr.txt'), $stderr.GetAwaiter().GetResult())
        $process.Dispose()
    }
    # Publish atomically so the Go poll never reads a partially written result.
    $temporary = Join-Path $Directory 'result.tmp'
    [IO.File]::WriteAllText($temporary, ($result | ConvertTo-Json -Compress))
    Move-Item -LiteralPath $temporary -Destination (Join-Path $Directory 'result.json') -Force
}
