param(
    [string]$Drive = $(if ($env:OMNI_DAV_DRIVE) { $env:OMNI_DAV_DRIVE } else { "Z:" })
)

$ErrorActionPreference = "Stop"

# 卸载可能仍处于连接状态的 WebDAV 盘符。
try {
    & net use $Drive /delete /y 2>$null | Out-Null
} catch {
}

foreach ($name in @("omni-dav-mount", "omni-dav")) {
    $task = Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
    if ($null -ne $task) {
        try {
            Stop-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
        } catch {
        }
        Unregister-ScheduledTask -TaskName $name -Confirm:$false
        Write-Output "removed scheduled task: $name"
    }
}
