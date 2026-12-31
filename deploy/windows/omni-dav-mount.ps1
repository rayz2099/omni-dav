#Requires -Version 5.1

param(
    [string]$HealthUrl = $(if ($env:OMNI_DAV_HEALTH_URL) { $env:OMNI_DAV_HEALTH_URL } else { "http://127.0.0.1:18080/healthz" }),
    [string]$DavUrl = $(if ($env:OMNI_DAV_URL) { $env:OMNI_DAV_URL } else { "http://127.0.0.1:18080/dav" }),
    [string]$Drive = $(if ($env:OMNI_DAV_DRIVE) { $env:OMNI_DAV_DRIVE } else { "Z:" }),
    [ValidateRange(1, 3600)]
    [int]$WaitSec = $(if ($env:OMNI_DAV_WAIT_SEC) { [int]$env:OMNI_DAV_WAIT_SEC } else { 30 })
)

$ErrorActionPreference = "Stop"
# Windows PowerShell 5.1 中关闭进度条，避免 Invoke-WebRequest 在后台计划任务里显著拖慢速度。
$ProgressPreference = "SilentlyContinue"

# 规范化盘符格式（如 "Z" 或 "Z:\" 统一转为 "Z:"），避免传给 net use 或 Test-Path 时格式异常。
$Drive = $Drive.Trim().TrimEnd('\')
if ($Drive -match '^[A-Za-z]$') {
    $Drive = "${Drive}:"
}
if ($Drive -notmatch '^[A-Za-z]:$') {
    [Console]::Error.WriteLine("invalid drive letter: '$Drive' (expected format like Z:)")
    exit 1
}
$Drive = $Drive.ToUpperInvariant()

# 已挂载时幂等退出，避免计划任务重复触发报错。
if (Test-Path -LiteralPath "$Drive\") {
    Write-Output "already mounted: $Drive"
    exit 0
}

$ready = $false
for ($i = 1; $i -le $WaitSec; $i++) {
    try {
        # 必须指定 -UseBasicParsing，防止 PS 5.1 在无桌面/计划任务上下文加载 IE 解析引擎失败。
        $resp = Invoke-WebRequest -UseBasicParsing -Uri $HealthUrl -TimeoutSec 2
        if ($resp.StatusCode -eq 200) {
            $ready = $true
            break
        }
    } catch {
        # 等待本地 omni-dav 网关监听就绪
    }
    Start-Sleep -Seconds 1
}

if (-not $ready) {
    [Console]::Error.WriteLine("omni-dav health check timed out after ${WaitSec}s: $HealthUrl")
    exit 1
}

& net use $Drive $DavUrl /persistent:no
if ($LASTEXITCODE -ne 0) {
    [Console]::Error.WriteLine("net use failed with exit code $LASTEXITCODE ($Drive -> $DavUrl)")
    # WebClient 未启动是最常见的挂载失败原因（常表现为 System error 67），输出可执行修复提示。
    $webClient = Get-Service -Name "WebClient" -ErrorAction SilentlyContinue
    if ($null -eq $webClient) {
        [Console]::Error.WriteLine("hint: Windows WebClient service was not found; ensure Desktop Experience / WebDAV client is installed.")
    } elseif ($webClient.Status -ne "Running") {
        [Console]::Error.WriteLine("hint: WebClient service is '$($webClient.Status)'. Run as Administrator: Set-Service WebClient -StartupType Automatic; Start-Service WebClient")
    }
    exit $LASTEXITCODE
}

Write-Output "mounted: $Drive -> $DavUrl"
