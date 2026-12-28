#!/usr/bin/env bash
# Build the service and self-contained desktop application for Debian/Ubuntu amd64.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
export PATH="/Applications/Docker.app/Contents/Resources/bin:$PATH"
version="$(cat "$root/linux/VERSION")"
[[ "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "Invalid linux/VERSION: $version" >&2; exit 1; }
out="${1:-$root/.local/deb}"
mkdir -p "$out"
out="$(cd "$out" && pwd)"
"$root/linux/scripts/prepare-sources.sh"
# The Docker build checks imported GLIBC_* symbols with objdump before packaging.
docker --context "${DOCKER_CONTEXT:-desktop-linux}" buildx build --platform linux/amd64 \
    --file "$root/linux/scripts/deb.Dockerfile" \
    --output "type=local,dest=$out" "$root"
package="$out/wayveil_${version}_amd64.deb"
test -f "$package"
printf '%s (%s bytes)\n' "$package" "$(wc -c < "$package" | tr -d ' ')"
