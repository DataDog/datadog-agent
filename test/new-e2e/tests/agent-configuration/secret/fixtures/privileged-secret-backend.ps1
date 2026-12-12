param([string]$Directory, [switch]$Cleanup)
$ErrorActionPreference = 'Stop'

if (Test-Path -LiteralPath $Directory) {
    $exe = Join-Path $Directory 'secret-backend.exe'
    if (Test-Path -LiteralPath $exe) {
        # Restore administrative access before PowerShell clears file attributes.
        $acl = Get-Acl $exe
        $acl.SetSecurityDescriptorSddlForm('O:BAG:SYD:P(A;;FA;;;SY)(A;;FA;;;BA)')
        Set-Acl $exe $acl
    }
    Remove-Item -LiteralPath $Directory -Recurse -Force
}
if ($Cleanup) { return }
New-Item -ItemType Directory -Force $Directory | Out-Null
$account = (Get-CimInstance Win32_Service -Filter "Name='datadogagent'").StartName
if ($account.StartsWith('.\')) { $account = $env:COMPUTERNAME + $account.Substring(1) }
$sid = (New-Object Security.Principal.NTAccount($account)).Translate([Security.Principal.SecurityIdentifier]).Value
$acl = Get-Acl $Directory
$acl.SetSecurityDescriptorSddlForm("O:BAG:SYD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;$sid)")
Set-Acl $Directory $acl
$exe = Join-Path $Directory 'secret-backend.exe'
$source = @'
using System;
using System.IO;
using System.Management;
using System.Security.Principal;

class SecretBackend {
    static void Main() {
        string request = Console.In.ReadToEnd();
        int me = System.Diagnostics.Process.GetCurrentProcess().Id;
        foreach (ManagementObject process in new ManagementObjectSearcher("SELECT ParentProcessId FROM Win32_Process WHERE ProcessId=" + me).Get()) {
            uint parent = (uint)process["ParentProcessId"];
            foreach (ManagementObject p in new ManagementObjectSearcher("SELECT Name FROM Win32_Process WHERE ProcessId=" + parent).Get()) {
                string log = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, "calls.log");
                File.AppendAllText(log, "user=" + WindowsIdentity.GetCurrent().User.Value + " parent=" + parent + ":" + p["Name"] + " request=" + request + Environment.NewLine);
            }
        }
        Console.Write("{\"privileged_hostname\":{\"value\":\"secret-resolved.example\"}}");
    }
}
'@
$sourcePath = Join-Path $Directory 'backend.cs'
Set-Content -LiteralPath $sourcePath -Value $source
& "$env:WINDIR\Microsoft.NET\Framework64\v4.0.30319\csc.exe" /nologo /r:System.Management.dll "/out:$exe" $sourcePath
if ($LASTEXITCODE -ne 0) { throw 'Could not compile the secret backend fixture' }

# Only the Agent service account may open the executable. Its parent directory
# remains accessible to SYSTEM so the failure under test is image access.
$acl = Get-Acl $exe
$acl.SetSecurityDescriptorSddlForm("O:BAG:SYD:P(A;;0x1200a9;;;$sid)")
Set-Acl $exe $acl
if ((Get-Acl $exe).Access.Count -ne 1) { throw 'Expected only the service-user ACE' }
Write-Output $sid
