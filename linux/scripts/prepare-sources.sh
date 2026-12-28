#!/usr/bin/env bash
# Prepare pinned Linux dependencies without modifying the mobile checkout.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
pins="$root/scripts/build-mobile-core.sh"
hysteria_revision="$(sed -n 's/^HYSTERIA_REVISION=//p' "$pins")"
hev_revision="$(sed -n 's/^HEV_REVISION=//p' "$pins")"
test -n "$hysteria_revision" && test -n "$hev_revision"
hysteria="$root/.local/upstream/hysteria"
hev="$root/.local/upstream/hev-socks5-tunnel"
hysteria_source=https://github.com/chromvoid/hysteria.git
hev_source=https://github.com/heiher/hev-socks5-tunnel.git
mkdir -p "$root/.local/upstream"
if [ ! -e "$hysteria/.git" ]; then
    git clone -q "$hysteria_source" "$hysteria"
fi
git -C "$hysteria" cat-file -e "$hysteria_revision^{commit}" 2>/dev/null || \
    git -C "$hysteria" fetch -q "$hysteria_source" "$hysteria_revision"
git -C "$hysteria" checkout -q --detach "$hysteria_revision"
if [ ! -e "$hev/.git" ]; then
    git clone -q "$hev_source" "$hev"
fi
git -C "$hev" cat-file -e "$hev_revision^{commit}" 2>/dev/null || \
    git -C "$hev" fetch -q "$hev_source" "$hev_revision"
# Remove only our recognized patch before changing the pinned revision.
if [ "$(git -C "$hev" rev-parse HEAD)" != "$hev_revision" ] && \
    [ "$(git -C "$hev" diff --name-only --ignore-submodules)" = $'src/hev-main.h\nsrc/hev-socks5-tunnel.c' ] && \
    [ "$(git -C "$hev" hash-object src/hev-main.h)" = 43b46d2c6637d41dad8bcdf62cc68561775a47ee ] && \
    [ "$(git -C "$hev" hash-object src/hev-socks5-tunnel.c)" = ea1ee4c06c0b355b85c1c4b0f6deefdb9fb68aa8 ] && \
    git -C "$hev" diff --cached --quiet --ignore-submodules; then
    git -C "$hev" apply --unidiff-zero --reverse --check "$root/native/hev/hev-reset-stop.patch"
    git -C "$hev" apply --unidiff-zero --reverse "$root/native/hev/hev-reset-stop.patch"
fi
git -C "$hev" checkout -q --detach "$hev_revision"
git -C "$hev" submodule update --init --recursive
if [ "$(git -C "$hev" hash-object src/hev-socks5-tunnel.c)" != ea1ee4c06c0b355b85c1c4b0f6deefdb9fb68aa8 ]; then
    git -C "$hev" apply --unidiff-zero --check "$root/native/hev/hev-reset-stop.patch"
    git -C "$hev" apply --unidiff-zero "$root/native/hev/hev-reset-stop.patch"
fi
test "$(git -C "$hev" hash-object src/hev-socks5-tunnel.c)" = ea1ee4c06c0b355b85c1c4b0f6deefdb9fb68aa8
test "$(git -C "$hev" hash-object src/hev-main.h)" = 43b46d2c6637d41dad8bcdf62cc68561775a47ee

# Patch a private copy. The mobile checkout and its tracked files stay pristine.
mkdir -p "$root/.local/native"
stage="$(mktemp -d "$root/.local/native/gateway-app.XXXXXXXX")"
trap 'rm -rf "$stage"' EXIT
git -C "$hysteria" archive "$hysteria_revision:app" | tar -xf - -C "$stage"
mkdir "$stage/core"
git -C "$hysteria" archive "$hysteria_revision:core" | tar -xf - -C "$stage/core"
patch -s -F 0 -d "$stage" -p1 < "$root/linux/native/gateway-udp.patch"
test "$(git hash-object "$stage/mobile/engine.go")" = bf8a97d1c2b6fd8b5e8874cb39068218f98528ed
patch -s -F 0 -d "$stage" -p1 < "$root/linux/native/gateway-race.patch"
test "$(git hash-object "$stage/mobile/engine.go")" = 72eda5892a22f48988296751408c5db0fad25a96
test "$(git hash-object "$stage/mobile/router.go")" = c833dc591405560a263984e2293e03320019ba8e
test "$(git hash-object "$stage/internal/socks5/server.go")" = 4199dceebb5c0f23495817f7d529953db1740143
test "$(git hash-object "$stage/core/client/gateway_udp.go")" = 016c657b386a9b23b3a65f6059ed2a0e8aa36eaa
app="$root/.local/native/gateway-app"
if [ -d "$app" ]; then
    mv "$app" "$stage.previous"
fi
mv "$stage" "$app"
trap - EXIT
if [ -d "$stage.previous" ]; then
    rm -rf "$stage.previous"
fi

# cgo compiles each upstream translation unit for the Go build's architecture.
# Keep generated wrappers outside linux/, so its source tree remains unchanged.
binding="$root/.local/native/linux-hev"
mkdir -p "$binding"
rm -f "$binding"/source_*.c "$binding"/source_*.S
cp "$root/linux/native/hev/go.mod" "$root/linux/native/hev/hev.go" "$root/linux/native/hev/lifecycle.c" "$binding/"
index=0
while IFS= read -r source; do
    index=$((index + 1))
    relative="${source#"$hev/"}"
    # Static-library linking picks these from HEV first; cgo links every object.
    case "$relative" in
        third-part/hev-task-system/src/lib/list/hev-list.c|third-part/hev-task-system/src/lib/rbtree/hev-rbtree.c)
            index=$((index - 1))
            continue
            ;;
    esac
    destination="$binding/source_$index.${source##*.}"
    if [ "$relative" = src/hev-main.c ]; then
        printf '#define hev_socks5_tunnel_run wayveil_hev_run\n#include "../../upstream/hev-socks5-tunnel/%s"\n' "$relative" > "$destination"
    else
        printf '#define YAML_VERSION_STRING "0.2.5"\n#include "../../upstream/hev-socks5-tunnel/%s"\n' "$relative" > "$destination"
    fi
done < <(find "$hev/src" "$hev/third-part/hev-task-system/src" "$hev/third-part/lwip/src" "$hev/third-part/yaml/src" \
    -type f \( -name '*.c' -o -name '*.S' \) ! -name hev-jni.c | LC_ALL=C sort)
printf 'Linux sources ready: Hysteria %s, HEV %s (%s translation units).\n' "$hysteria_revision" "$hev_revision" "$index"
