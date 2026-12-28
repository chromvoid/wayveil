#!/usr/bin/env bash
# Build the x64 service on the Mac, then the Compose image and WiX MSI in Windows.
# Usage: build-msi.sh [version]; the override is for upgrade/downgrade tests.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
export PATH="/Applications/Docker.app/Contents/Resources/bin:$PATH"
vm="${WAYVEIL_WIN_VM:?Set WAYVEIL_WIN_VM}"
version="${1:-$(cat "$root/linux/VERSION")}"
python3 - "$version" <<'PY'
import re
import sys
version = sys.argv[1]
if not re.fullmatch(r'(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)', version):
    sys.exit('The MSI version must contain three non-negative integers.')
if any(int(part) > limit for part, limit in zip(version.split('.'), (255, 255, 65535))):
    sys.exit('The MSI version exceeds the Windows Installer limits (255.255.65535).')
PY
product_code="$(python3 - "$version" <<'PY'
import sys
import uuid
print(uuid.uuid5(uuid.UUID('dfaf3be0-fa55-4ed9-a980-010baa8c9d32'), sys.argv[1]))
PY
)"
mkdir -p "$root/.local/windows"
work="$(mktemp -d "$root/.local/windows/.msi-build.XXXXXX")"
remote="C:/wt-msi/$(basename "$work")"
cleanup() {
    result=$?
    trap - EXIT
    if ! ssh -o BatchMode=yes "$vm" "\$ErrorActionPreference = 'Stop'; if (Test-Path '$remote') { & cmd.exe /d /c rmdir /s /q ('\\\\?\\' + '$remote'.Replace('/', '\\')); if (\$LASTEXITCODE -ne 0) { exit \$LASTEXITCODE } }; if ((Test-Path C:/wt-msi) -and -not (Get-ChildItem C:/wt-msi -Force)) { Remove-Item C:/wt-msi }; exit 0"; then
        echo "Windows build cleanup failed: $remote" >&2
        result=1
    fi
    rm -rf "$work"
    exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
image='golang:1.27.3@sha256:f20d83a83e18dbd2a4714b8ffd4b30b287b6243962dd75608e86abcc63ba4efc'
mkdir -p "$work/service"
"$root/linux/scripts/prepare-sources.sh"
docker --context "${DOCKER_CONTEXT:-desktop-linux}" run --rm \
    -v "$root:/repo" -w /repo/linux -e GOOS=windows -e GOARCH=amd64 -e CGO_ENABLED=0 \
    -v wayveil-gomod:/go/pkg/mod -v wayveil-gocache:/root/.cache/go-build \
    "$image" go build -trimpath -ldflags "-s -w -X main.Version=$version -X wayveil/linux/internal/access.AppVersion=$version" \
    -o "/repo/${work#"$root/"}/service/wayveil.exe" ./cmd/wayveil
"$root/windows/scripts/build-hev.sh"
cp -R "$root/.local/windows/hev" "$work/service/hev"
# Copy only the desktop sources and shared assets it consumes, including local edits.
COPYFILE_DISABLE=1 tar --no-xattrs --exclude=build --exclude=.gradle --exclude=.kotlin \
    -czf "$work/source.tar.gz" -C "$root" desktop linux/VERSION windows/packaging LICENSE \
    android/app/src/main/assets/portal.agsl android/app/src/main/res/drawable \
    ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png
ssh -o BatchMode=yes "$vm" "New-Item -ItemType Directory -Force '$remote/source', '$remote/packaging' | Out-Null"
scp -q "$work/source.tar.gz" "$vm:$remote/source.tar.gz"
scp -q "$root/windows/packaging/build.ps1" "$vm:$remote/packaging/build.ps1"
scp -q -r "$work/service" "$vm:$remote/service"
ssh -o BatchMode=yes "$vm" \
    "& powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File '$remote/packaging/build.ps1' -Version '$version' -ProductCode '$product_code'; exit \$LASTEXITCODE"
package="Wayveil-$version-x64.msi"
scp -q "$vm:$remote/$package" "$root/.local/windows/$package"
printf '%s (%s bytes)\n' "$root/.local/windows/$package" "$(wc -c < "$root/.local/windows/$package" | tr -d ' ')"
