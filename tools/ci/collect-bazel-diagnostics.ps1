param(
    [Parameter(Mandatory = $true)]
    [string] $WorkspaceRoot,
    [Parameter(Mandatory = $true)]
    [string] $WorkingDirectory,
    [Parameter(Mandatory = $true)]
    [string] $Destination,
    [string] $Name = 'rtloader'
)

$ErrorActionPreference = 'Stop'

try {
    $workspace = (Resolve-Path -LiteralPath $WorkspaceRoot).Path
    $workingDirectory = (Resolve-Path -LiteralPath $WorkingDirectory).Path

    $files = @()
    $profilePath = Join-Path $workspace 'bazel-invocation.profile.gz'
    if (Test-Path -LiteralPath $profilePath -PathType Leaf) {
        $files += [pscustomobject]@{ Name = 'bazel-invocation.profile.gz'; Path = $profilePath }
    }

    # PowerShell variables are case-insensitive: this loop must not reuse $Name (the capture name parameter).
    foreach ($fileName in @('bazel-invocation.exec.zst', 'bazel-invocation.grpc.log')) {
        $path = Join-Path $workingDirectory $fileName
        if (-not (Test-Path -LiteralPath $path -PathType Leaf)) {
            $path = Join-Path $workspace $fileName
        }
        if (Test-Path -LiteralPath $path -PathType Leaf) {
            $files += [pscustomobject]@{ Name = $fileName; Path = $path }
        }
    }

    if ($files.Count -eq 0) {
        Write-Warning 'No Bazel invocation diagnostic files were found.'
        exit 0
    }

    New-Item -ItemType Directory -Path $Destination -Force | Out-Null
    $captureDirectory = Join-Path $Destination ($Name + '-' + [DateTime]::UtcNow.ToString('yyyyMMddTHHmmssfffZ'))
    New-Item -ItemType Directory -Path $captureDirectory -Force | Out-Null
    foreach ($file in $files) {
        Copy-Item -LiteralPath $file.Path -Destination (Join-Path $captureDirectory $file.Name) -Force
    }

    @(
        "CapturedAtUtc=$([DateTime]::UtcNow.ToString('o'))"
        "PipelineId=$env:CI_PIPELINE_ID"
        "JobId=$env:CI_JOB_ID"
        "WorkspaceRoot=$workspace"
        "WorkingDirectory=$workingDirectory"
    ) | Set-Content -LiteralPath (Join-Path $captureDirectory 'manifest.txt') -Encoding utf8

    Write-Host "Saved $($files.Count) Bazel diagnostic file(s) to $captureDirectory"
} catch {
    Write-Warning "Failed to preserve Bazel diagnostics: $_"
}

# Diagnostics are best-effort and must not change the Bazel command's exit status.
exit 0
