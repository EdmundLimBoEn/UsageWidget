$ErrorActionPreference = "Stop"
$PSNativeCommandUseErrorActionPreference = $false
$installer = Join-Path $PSScriptRoot "../server/deploy/install-windows.ps1"
$temp = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid().ToString())
$previousLocalAppData = $env:LOCALAPPDATA
$previousCrossUsageUrl = $env:CROSSUSAGE_URL
$script:healthCalls = 0
$script:output = @()

try {
    $env:LOCALAPPDATA = $temp
    $env:CROSSUSAGE_URL = ""
    $dataDirectory = Join-Path $temp "UsageWidget"
    New-Item -ItemType Directory -Path $dataDirectory -Force | Out-Null
    '{}' | Set-Content (Join-Path $dataDirectory "server.json")
    $stub = Join-Path $temp "tailscale.cmd"
    @'
@echo off
if "%1"=="status" (
    echo {"Self":{"DNSName":"test.example.ts.net."}}
    exit /b 0
)
if "%1"=="serve" exit /b 23
exit /b 99
'@ | Set-Content -LiteralPath $stub -Encoding ascii

    function Get-Command {
        param($Name, $ErrorAction)
        if ($Name -ne "tailscale.exe") { throw "Unexpected command lookup" }
        [pscustomobject]@{ Source = $stub }
    }
    function New-ScheduledTaskAction { param($Execute, $Argument) @{} }
    function New-ScheduledTaskTrigger { param([switch]$AtLogOn, $User) @{} }
    function Register-ScheduledTask { param($TaskName, $Action, $Trigger, [switch]$Force) }
    function Start-ScheduledTask { param($TaskName) }
    function Invoke-RestMethod {
        param($Headers, $Uri)
        $script:healthCalls++
        @{ service = "ok" }
    }

    $failure = $null
    try {
        & $installer 6>&1 | ForEach-Object { $script:output += "$_" }
    } catch {
        $failure = $_.Exception.Message
    }
    if ($failure -ne "Tailscale Serve failed (exit code 23)") {
        throw "Installer did not stop with the expected Serve failure"
    }
    if ($script:healthCalls -ne 0 -or ($script:output -match "UsageWidget is healthy")) {
        throw "Installer continued toward public pairing after Serve failed"
    }
    Write-Host "Windows installer Serve failure test passed"
} finally {
    $env:LOCALAPPDATA = $previousLocalAppData
    $env:CROSSUSAGE_URL = $previousCrossUsageUrl
    Remove-Item -LiteralPath $temp -Recurse -Force
}

# The expected native failure must not become the test runner exit code.
exit 0
