#Requires -Version 5.1

param(
    [string]$BinDir = $(Join-Path $env:USERPROFILE ".local\bin"),
    [string]$ConfigPath = $(Join-Path $env:USERPROFILE ".config\omni-dav\config.json"),
    [string]$Drive = "",
    [string]$DavUrl = "",
    [string]$HealthUrl = ""
)

$ErrorActionPreference = "Stop"

if ([string]::IsNullOrWhiteSpace($env:USERPROFILE)) {
    [Console]::Error.WriteLine("USERPROFILE environment variable is not set")
    exit 1
}

$exePath = Join-Path $BinDir "omni-dav.exe"
$mountScriptSrc = Join-Path $PSScriptRoot "omni-dav-mount.ps1"
$mountScriptDst = Join-Path $BinDir "omni-dav-mount.ps1"

if (-not (Test-Path -LiteralPath $exePath)) {
    [Console]::Error.WriteLine("missing binary: $exePath (build omni-dav.exe and place it under $BinDir first)")
    exit 1
}

New-Item -ItemType Directory -Force -Path $BinDir | Out-Null

# 仅在源脚本存在且与目标路径不同时复制，避免从目标目录直接执行脚本时 Copy-Item 自覆盖报错。
if (Test-Path -LiteralPath $mountScriptSrc) {
    $srcFull = [System.IO.Path]::GetFullPath($mountScriptSrc)
    $dstFull = [System.IO.Path]::GetFullPath($mountScriptDst)
    if (-not [string]::Equals($srcFull, $dstFull, [System.StringComparison]::OrdinalIgnoreCase)) {
        Copy-Item -Force -LiteralPath $mountScriptSrc -Destination $mountScriptDst
    }
}
if (-not (Test-Path -LiteralPath $mountScriptDst)) {
    [Console]::Error.WriteLine("missing mount script: $mountScriptDst")
    exit 1
}

# 使用完整 Windows 身份（含域/本机前缀），避免在域环境或 Microsoft 账号下仅传 $env:USERNAME 匹配失败。
$currentUser = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$principal = New-ScheduledTaskPrincipal -UserId $currentUser -LogonType Interactive -RunLevel Limited

# 任务 1：登录后隐藏窗口常驻启动 omni-dav serve，异常退出自动重启。
$serveArgs = "serve"
$defaultCfgPath = Join-Path $env:USERPROFILE ".config\omni-dav\config.json"
if (-not [string]::Equals([System.IO.Path]::GetFullPath($ConfigPath), [System.IO.Path]::GetFullPath($defaultCfgPath), [System.StringComparison]::OrdinalIgnoreCase)) {
    $serveArgs = "serve --config `"$ConfigPath`""
}

$serveAction = New-ScheduledTaskAction -Execute $exePath -Argument $serveArgs -WorkingDirectory $BinDir
$serveTrigger = New-ScheduledTaskTrigger -AtLogOn -User $currentUser
$serveSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -MultipleInstances IgnoreNew `
    -ExecutionTimeLimit (New-TimeSpan -Seconds 0) `
    -RestartCount 999 `
    -RestartInterval (New-TimeSpan -Minutes 1)

Register-ScheduledTask -TaskName "omni-dav" -Action $serveAction -Trigger $serveTrigger -Principal $principal -Settings $serveSettings -Force | Out-Null

# 任务 2：登录后延迟 5 秒等待网关 /healthz 就绪并自动映射网络盘符。
$mountArgList = @(
    "-NoProfile",
    "-WindowStyle", "Hidden",
    "-ExecutionPolicy", "Bypass",
    "-File", "`"$mountScriptDst`""
)
if (-not [string]::IsNullOrWhiteSpace($Drive)) {
    $mountArgList += @("-Drive", "`"$Drive`"")
}
if (-not [string]::IsNullOrWhiteSpace($DavUrl)) {
    $mountArgList += @("-DavUrl", "`"$DavUrl`"")
}
if (-not [string]::IsNullOrWhiteSpace($HealthUrl)) {
    $mountArgList += @("-HealthUrl", "`"$HealthUrl`"")
}
$mountArgs = $mountArgList -join " "

$mountAction = New-ScheduledTaskAction -Execute "powershell.exe" -Argument $mountArgs -WorkingDirectory $BinDir
$mountTrigger = New-ScheduledTaskTrigger -AtLogOn -User $currentUser
$mountTrigger.Delay = "PT5S"
$mountSettings = New-ScheduledTaskSettingsSet `
    -AllowStartIfOnBatteries `
    -DontStopIfGoingOnBatteries `
    -MultipleInstances IgnoreNew `
    -ExecutionTimeLimit (New-TimeSpan -Minutes 5)

Register-ScheduledTask -TaskName "omni-dav-mount" -Action $mountAction -Trigger $mountTrigger -Principal $principal -Settings $mountSettings -Force | Out-Null

if (-not (Test-Path -LiteralPath $ConfigPath)) {
    Write-Output "registered scheduled tasks (omni-dav, omni-dav-mount), skipped Start-ScheduledTask because $ConfigPath does not exist yet."
    Write-Output "next steps:"
    Write-Output "  1. create $ConfigPath (see docs/windows-mount.md)"
    Write-Output "  2. if using a Baidu tenant, run: `"$exePath`" auth --tenant main"
    Write-Output "  3. re-run: `"$PSCommandPath`""
    exit 0
}

Start-ScheduledTask -TaskName "omni-dav"
Start-ScheduledTask -TaskName "omni-dav-mount"
Write-Output "started scheduled tasks: omni-dav, omni-dav-mount"
