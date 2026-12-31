#Requires -Version 5.1

param(
    [string]$Drive = $(if ($env:OMNI_DAV_DRIVE) { $env:OMNI_DAV_DRIVE } else { "Z:" })
)

$ErrorActionPreference = "Stop"

# 规范化盘符格式，确保传入 net use 时为标准 "X:" 形态。
$Drive = $Drive.Trim().TrimEnd('\')
if ($Drive -match '^[A-Za-z]$') {
    $Drive = "${Drive}:"
}
if ($Drive -notmatch '^[A-Za-z]:$') {
    [Console]::Error.WriteLine("invalid drive letter: '$Drive' (expected format like Z:)")
    exit 1
}
$Drive = $Drive.ToUpperInvariant()

# 卸载可能仍处于连接状态的 WebDAV 盘符（PS 5.1 下 2>$null 在 ErrorAction=Stop 时可能抛出 NativeCommandError，故显式捕获）。
$netUseExit = 1
try {
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    & net use $Drive /delete /y 2>$null | Out-Null
    $netUseExit = $LASTEXITCODE
} finally {
    $ErrorActionPreference = $prevEap
}
if ($netUseExit -eq 0) {
    Write-Output "disconnected drive: $Drive"
} else {
    Write-Output "drive not mounted (skipped): $Drive"
}

foreach ($name in @("omni-dav-mount", "omni-dav")) {
    $task = Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        if ($task.State -eq "Running") {
            try {
                Stop-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
            } catch {
                # 停止失败时仍继续卸载计划任务，避免残留孤儿任务。
            }
        }
        Unregister-ScheduledTask -TaskName $name -Confirm:$false
        Write-Output "removed scheduled task: $name"
    } else {
        Write-Output "scheduled task not found (skipped): $name"
    }
}
