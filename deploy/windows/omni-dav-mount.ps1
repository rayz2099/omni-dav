param(
    [string]$HealthUrl = $(if ($env:OMNI_DAV_HEALTH_URL) { $env:OMNI_DAV_HEALTH_URL } else { "http://127.0.0.1:18080/healthz" }),
    [string]$DavUrl = $(if ($env:OMNI_DAV_URL) { $env:OMNI_DAV_URL } else { "http://127.0.0.1:18080/dav" }),
    [string]$Drive = $(if ($env:OMNI_DAV_DRIVE) { $env:OMNI_DAV_DRIVE } else { "Z:" }),
    [int]$WaitSec = $(if ($env:OMNI_DAV_WAIT_SEC) { [int]$env:OMNI_DAV_WAIT_SEC } else { 30 })
)

$ErrorActionPreference = "Stop"

# 已挂载时幂等退出，避免重复执行任务计划程序报错。
if (Test-Path "$Drive\") {
    Write-Output "already mounted: $Drive"
    exit 0
}

$ready = $false
for ($i = 1; $i -le $WaitSec; $i++) {
    try {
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
    exit $LASTEXITCODE
}
