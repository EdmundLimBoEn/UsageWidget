$ErrorActionPreference = "Stop"
$PSNativeCommandUseErrorActionPreference = $false
$installer = Join-Path $PSScriptRoot "../server/deploy/install-windows.ps1"
$temp = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid().ToString())
$previousLocalAppData = $env:LOCALAPPDATA
$previousCrossUsageUrl = $env:CROSSUSAGE_URL
# The installer runs in its own script scope; mutate shared state in the mock.
$healthState = @{ Calls = 0 }
$script:output = @()

try {
    $env:LOCALAPPDATA = $temp
    $env:CROSSUSAGE_URL = ""
    $dataDirectory = Join-Path $temp "UsageWidget"
    New-Item -ItemType Directory -Path $dataDirectory -Force | Out-Null
    '{"LISTEN_ADDR":"127.0.0.1:18377","USAGEWIDGET_TOKEN":"fixture-token"}' | Set-Content (Join-Path $dataDirectory "server.json")
    $stub = Join-Path $temp "tailscale.cmd"
    @'
@echo off
if "%1"=="status" (
    echo {"Self":{"DNSName":"test.example.ts.net."}}
    exit /b 0
)
if not "%1"=="serve" exit /b 99
:next
if "%1"=="" exit /b 99
if "%1"=="http://127.0.0.1:18377" exit /b 23
shift
goto next
'@ | Set-Content -LiteralPath $stub -Encoding ascii

    function Get-Command {
        param($Name, $ErrorAction)
        if ($Name -ne "tailscale.exe") { throw "Unexpected command lookup" }
        [pscustomobject]@{ Source = $stub }
    }
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    $taskState = @{ Task = $null; Registered = 0; Started = 0; Force = $false }
    function Get-ScheduledTask {
        param($TaskPath)
        if ($TaskPath -ne '\') { throw "Wrong task path" }
        $taskState.Task
    }
    function New-ScheduledTaskAction { param($Execute, $Argument) @{} }
    function New-ScheduledTaskTrigger { param([switch]$AtLogOn, $User) @{} }
    function Register-ScheduledTask {
        param($TaskName, $TaskPath, $Action, $Trigger, $User, [switch]$Force)
        $taskState.Registered++
        $taskState.Force = [bool]$Force
        if ($User -ne $identity.Name) { throw "Wrong registration user" }
    }
    function Start-ScheduledTask { param($TaskName, $TaskPath) $taskState.Started++ }
    $expectedHealthUrl = "http://127.0.0.1:18377/v1/health"
    function Invoke-RestMethod {
        param($Headers, $Uri)
        $healthState.Calls++
        if ($Uri -ne $expectedHealthUrl -or $Headers.Authorization -ne "Bearer fixture-token") {
            throw "Wrong health-check endpoint or authorization"
        }
        if ($healthState.Calls -eq 2) { throw "Final health check reached" }
        @{ service = "ok" }
    }

    $taskState.Task = [pscustomobject]@{
        TaskName = "UsageWidget Server"
        Principal = [pscustomobject]@{ UserId = "S-1-5-32-546" }
    }
    $failure = $null
    try { & $installer } catch { $failure = $_.Exception.Message }
    if ($failure -ne "UsageWidget Server task belongs to another user" -or $taskState.Registered -ne 0 -or $taskState.Started -ne 0) {
        throw "Installer did not leave the foreign task untouched (failure: $failure)"
    }
    Write-Host "Windows installer foreign task ownership test passed"

    $taskState.Task = $null
    $failure = $null
    try {
        & $installer 6>&1 | ForEach-Object { $script:output += "$_" }
    } catch {
        $failure = $_.Exception.Message
    }
    if ($failure -ne "Tailscale Serve failed (exit code 23)") {
        throw "Installer did not stop with the expected Serve failure"
    }
    if ($healthState.Calls -ne 0 -or ($script:output -match "UsageWidget is healthy")) {
        throw "Installer continued toward public pairing after Serve failed"
    }
    if ($taskState.Registered -ne 1 -or $taskState.Started -ne 1 -or $taskState.Force) {
        throw "Fresh installation did not register without replacement"
    }
    Write-Host "Windows installer Serve failure test passed"

    # Allow Serve to succeed, then stop after verifying both health requests,
    # before the installer attempts to execute the pairing binary.
    (Get-Content -LiteralPath $stub -Raw).Replace("exit /b 23", "exit /b 0") | Set-Content -LiteralPath $stub -Encoding ascii
    $taskState.Task = [pscustomobject]@{
        TaskName = "UsageWidget Server"
        Principal = [pscustomobject]@{ UserId = $identity.Name }
    }
    function Start-Sleep { param($Seconds) }
    $failure = $null
    try {
        & $installer 6>&1 | ForEach-Object { $script:output += "$_" }
    } catch {
        $failure = $_.Exception.Message
    }
    if ($failure -ne "Final health check reached" -or $healthState.Calls -ne 2) {
        throw "Installer did not check health twice on the configured port (calls: $($healthState.Calls), failure: $failure)"
    }
    if ($taskState.Registered -ne 2 -or $taskState.Started -ne 2 -or -not $taskState.Force) {
        throw "Same-user installation did not update the task"
    }
    Write-Host "Windows installer configured health port test passed"

    '{"LISTEN_ADDR":"[::1]:18377","USAGEWIDGET_TOKEN":"fixture-token"}' | Set-Content (Join-Path $dataDirectory "server.json")
    (Get-Content -LiteralPath $stub -Raw).Replace("http://127.0.0.1:18377", "http://[::1]:18377") | Set-Content -LiteralPath $stub -Encoding ascii
    $expectedHealthUrl = "http://[::1]:18377/v1/health"
    $healthState.Calls = 0
    $failure = $null
    try {
        & $installer 6>&1 | ForEach-Object { $script:output += "$_" }
    } catch {
        $failure = $_.Exception.Message
    }
    if ($failure -ne "Final health check reached" -or $healthState.Calls -ne 2) {
        throw "Installer did not check health twice on IPv6 loopback (calls: $($healthState.Calls), failure: $failure)"
    }
    Write-Host "Windows installer IPv6 health target test passed"
} finally {
    $env:LOCALAPPDATA = $previousLocalAppData
    $env:CROSSUSAGE_URL = $previousCrossUsageUrl
    Remove-Item -LiteralPath $temp -Recurse -Force
}

# The expected native failure must not become the test runner exit code.
exit 0
