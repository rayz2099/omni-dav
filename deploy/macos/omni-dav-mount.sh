#!/usr/bin/env bash
set -euo pipefail

# macOS LaunchAgent 挂载脚本：等待本地 omni-dav /healthz 就绪后执行只读 WebDAV 挂载。
health_url="${OMNI_DAV_HEALTH_URL:-http://127.0.0.1:18080/healthz}"
dav_url="${OMNI_DAV_URL:-http://omni-dav:18080/dav}"
mount_dir="${OMNI_DAV_MOUNT_DIR:-$HOME/mnt/omni-dav}"
wait_sec="${OMNI_DAV_WAIT_SEC:-30}"

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "omni-dav-mount only supports macOS" >&2
  exit 1
fi

# 已挂载时幂等退出，避免重复运行 launchctl 或手动调用报错。
if mount | grep -Fq " on ${mount_dir} ("; then
  echo "already mounted: ${mount_dir}"
  exit 0
fi

ready=0
for ((i = 1; i <= wait_sec; i++)); do
  if curl -fsS --max-time 2 "$health_url" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done

if [[ "$ready" -ne 1 ]]; then
  echo "omni-dav health check timed out after ${wait_sec}s: ${health_url}" >&2
  exit 1
fi

mkdir -p "$mount_dir"
exec /sbin/mount_webdav -v omni-dav -o rdonly "$dav_url" "$mount_dir"
