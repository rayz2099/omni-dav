$ErrorActionPreference = "Stop"

$binDir = Join-Path $env:USERPROFILE ".local\bin"
$exePath = Join-Path $binDir "omni-dav.exe"
$mountScriptSrc = Join-Path $PSScriptRoot "omni-dav-mount.ps1"
$mountScriptDst = Join-Path $binDir "omni-dav-mount.ps1"
$cfgFile = Join-Path $env:USERPROFILE ".config\omni-dav\config.json"

if (-not (Test-Path $exePath)) {
    [Console]::Error.WriteLine("missing binary: $exePath (build omni-dav.exe and place it under $binDir first)")
    exit 1
}

New-Item -ItemType Directory -Force -Path $binDir | Out-Null
if (Test-Path $mountScriptSrc) {
    Copy-Item -Force -Path $mountScriptSrc -Destination $mountScriptDst
}
if (-not (Test-Path $mountScriptDst)) {
    [Console]::Error.WriteLine("missing mount script: $mountScriptDst")
    exit 1
}

$principal = New-ScheduledTaskPrincipal -UserId $env:USERNAME -LogonType Interactive -RunLevel Limited

# 任务 1：登录后隐藏窗口常驻启动 omni-dav serve，异常退出自动重启。
$serveAction = New-ScheduledTaskAction -Execute $exePath -Argument "serve"
$serveTrigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$serveSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit (New-TimeSpan -Seconds 0) `
    -RestartCount 999 `
    -RestartInterval (New-TimeSpan -Minutes 1)

Register-ScheduledTask -TaskName "omni-dav" -Action $serveAction -Trigger $serveTrigger -Principal $principal -Settings $serveSettings -Force | Out-Null

# 任务 2：登录后延迟 5 秒等待网关 /healthz 就绪并自动映射只读网络盘符。
$mountArgs = "-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File `"$mountScriptDst`""
$mountAction = New-ScheduledTaskAction -Execute "powershell.exe" -Argument $mountArgs
$mountTrigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
$mountTrigger.Delay = "PT5S"
$mountSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit (New-TimeSpan -Minutes 5)

Register-ScheduledTask -TaskName "omni-dav-mount" -Action $mountAction -Trigger $mountTrigger -Principal $principal -Settings $mountSettings -Force | Out-Null

if (-not (Test-Path $cfgFile)) {
    Write-Output "registered scheduled tasks (omni-dav, omni-dav-mount), skipped Start-ScheduledTask because $cfgFile does not exist yet."
    Write-Output "next steps:"
    Write-Output "  1. create $cfgFile (see docs/windows-mount.md)"
    Write-Output "  2. run: $exePath auth --tenant main"
    Write-Output "  3. re-run: $PSCommandPath"
    exit 0
}

Start-ScheduledTask -TaskName "omni-dav"
Start-ScheduledTask -TaskName "omni-dav-mount"
Write-Output "started scheduled tasks: omni-dav, omni-dav-mount"
