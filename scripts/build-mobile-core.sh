#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (c) 2026 ChromVoid LLC

set -euo pipefail

ANDROID_ONLY=false
if [ "${1:-}" = "--android-only" ] && [ "$#" = 1 ]; then
    ANDROID_ONLY=true
elif [ "$#" != 0 ]; then
    echo "Usage: build-mobile-core.sh [--android-only]" >&2
    exit 1
fi

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
HYSTERIA="$ROOT/.local/upstream/hysteria"
HYSTERIA_REVISION=630b93619936e62e2f0c78e9f5888a6402717a46
HEV="$ROOT/.local/upstream/hev-socks5-tunnel"
HEV_REVISION=55cc2efc280f3a72ffc60ce856772b57f5122e9c
BUILD="$ROOT/.local/native/hev"
APPLE_HEV="$BUILD/apple/source"
if "$ANDROID_ONLY"; then
    # CI supplies its pinned Go toolchain through PATH.
    export PATH="$ROOT/.local/tools/bin:$PATH"
else
    export PATH="$ROOT/.local/tools/go/bin:$ROOT/.local/tools/bin:$PATH"
    # The iOS overlay targets this runtime's arm64 trampoline and event layout.
    if [ "$(go env GOVERSION)" != go1.27.3 ]; then
        echo "The iOS runtime patch requires Go 1.27.3." >&2
        exit 1
    fi
fi
export GOBIN="$ROOT/.local/tools/bin"
export ANDROID_HOME="${ANDROID_HOME:-$HOME/Library/Android/sdk}"
export ANDROID_NDK_HOME="${ANDROID_NDK_HOME:-$ANDROID_HOME/ndk/29.0.13846066}"

mkdir -p "$GOBIN" "$BUILD" "$ROOT/android/app/libs"
if ! "$ANDROID_ONLY"; then
    mkdir -p "$ROOT/ios/Frameworks"
fi
if [ ! -e "$HYSTERIA/.git" ]; then
    git clone --branch wayveil-mobile https://github.com/chromvoid/hysteria.git "$HYSTERIA"
    git -C "$HYSTERIA" checkout --detach "$HYSTERIA_REVISION"
fi
test "$(git -C "$HYSTERIA" rev-parse HEAD)" = "$HYSTERIA_REVISION"
# Build the mobile-only entry changes without modifying the pinned checkout.
mobile_source="$BUILD/hysteria-$HYSTERIA_REVISION"
mkdir -p "$mobile_source"
git -C "$HYSTERIA" archive "$HYSTERIA_REVISION" | tar -xf - -C "$mobile_source"
patch -d "$mobile_source" -p1 -F0 < "$ROOT/native/go/isp-entry.patch"
HYSTERIA="$mobile_source"
# Refuse GPL modules in what each mobile target actually links.
for target in android/arm64 android/amd64 ios/arm64; do
    modules="$(cd "$HYSTERIA/app" && GOWORK=off GOOS="${target%/*}" GOARCH="${target#*/}" CGO_ENABLED=1 \
        go list -deps -f '{{with .Module}}{{.Path}}{{end}}' ./mobile)"
    if grep -Eq '^github\.com/(sagernet|metacubex|anytls)/' <<< "$modules"; then
        echo "The mobile core links a forbidden GPL module for $target." >&2
        exit 1
    fi
done
# The core tests its routing decisions against a copy of the shared fixture.
cmp "$HYSTERIA/app/mobile/testdata/routing-decisions.json" "$ROOT/routing/testdata/decisions.json"
if [ ! -e "$HEV/.git" ]; then
    git clone https://github.com/heiher/hev-socks5-tunnel.git "$HEV"
    git -C "$HEV" checkout --detach "$HEV_REVISION"
fi
test "$(git -C "$HEV" rev-parse HEAD)" = "$HEV_REVISION"
git -C "$HEV" submodule update --init --recursive
if [ "$(git -C "$HEV" hash-object src/hev-socks5-tunnel.c)" != ea1ee4c06c0b355b85c1c4b0f6deefdb9fb68aa8 ]; then
    git -C "$HEV" apply --unidiff-zero --check "$ROOT/native/hev/hev-reset-stop.patch"
    git -C "$HEV" apply --unidiff-zero "$ROOT/native/hev/hev-reset-stop.patch"
fi
test "$(git -C "$HEV" hash-object src/hev-socks5-tunnel.c)" = ea1ee4c06c0b355b85c1c4b0f6deefdb9fb68aa8
test "$(git -C "$HEV" hash-object src/hev-main.h)" = 43b46d2c6637d41dad8bcdf62cc68561775a47ee

build_apple() {
    local sdk="$1" arch="$2" output="$BUILD/apple/$1-$2"
    local deps="$HEV/third-part"
    local minimum_version="-m$sdk-version-min=16.0"
    if [ "$sdk" = macosx ]; then
        minimum_version="-mmacosx-version-min=13.0"
    else
        deps="$BUILD/apple/ios-deps"
    fi
    mkdir -p "$output"
    ln -sfn "$deps" "$APPLE_HEV/third-part"
    make -C "$APPLE_HEV" clean
    make -C "$APPLE_HEV" \
        PP="xcrun --sdk $sdk clang" CC="xcrun --sdk $sdk clang" \
        CFLAGS="-arch $arch $minimum_version" \
        LFLAGS="-arch $arch $minimum_version" static
    libtool -static -o "$output/libhev-socks5-tunnel.a" \
        "$APPLE_HEV/bin/libhev-socks5-tunnel.a" \
        "$deps/lwip/bin/liblwip.a" \
        "$deps/yaml/bin/libyaml.a" \
        "$deps/hev-task-system/bin/libhev-task-system.a"
}

if ! "$ANDROID_ONLY"; then
    # The Apple packet bridge can temporarily fill its datagram receive queue.
    mkdir -p "$APPLE_HEV"
    cp "$HEV/Makefile" "$HEV/build.mk" "$APPLE_HEV/"
    rm -rf "$APPLE_HEV/src"
    cp -R "$HEV/src" "$APPLE_HEV/src"
    git -C "$HEV" rev-parse --short HEAD > "$APPLE_HEV/.rev-id"
    patch -d "$APPLE_HEV/src" -p1 -F0 < "$ROOT/native/hev/hev-tcp-output-backpressure.patch"
    # A zero-timeout kevent arms a timer for every nonblocking poll on iOS.
    ios_deps="$BUILD/apple/ios-deps"
    mkdir -p "$ios_deps"
    for lib in lwip yaml wintun; do
        ln -sfn "$HEV/third-part/$lib" "$ios_deps/$lib"
    done
    rm -rf "$ios_deps/hev-task-system"
    cp -R "$HEV/third-part/hev-task-system" "$ios_deps/"
    patch -d "$ios_deps/hev-task-system/src/kern/io" -p1 -F0 < "$ROOT/native/hev/hev-ios-kqueue.patch"
    build_apple iphoneos arm64
    build_apple iphonesimulator arm64
    build_apple iphonesimulator x86_64
    build_apple macosx arm64
    build_apple macosx x86_64
    mkdir -p "$BUILD/apple/iphonesimulator-universal" "$BUILD/apple/macosx-universal" "$BUILD/apple/include/HevSocks5Tunnel"
    lipo -create "$BUILD/apple/iphonesimulator-arm64/libhev-socks5-tunnel.a" \
        "$BUILD/apple/iphonesimulator-x86_64/libhev-socks5-tunnel.a" \
        -output "$BUILD/apple/iphonesimulator-universal/libhev-socks5-tunnel.a"
    lipo -create "$BUILD/apple/macosx-arm64/libhev-socks5-tunnel.a" \
        "$BUILD/apple/macosx-x86_64/libhev-socks5-tunnel.a" \
        -output "$BUILD/apple/macosx-universal/libhev-socks5-tunnel.a"
    cp "$HEV/src/hev-main.h" "$HEV/module.modulemap" "$BUILD/apple/include/HevSocks5Tunnel/"
    rm -rf "$ROOT/ios/Frameworks/HevSocks5Tunnel.xcframework"
    xcodebuild -create-xcframework \
        -library "$BUILD/apple/iphoneos-arm64/libhev-socks5-tunnel.a" -headers "$BUILD/apple/include" \
        -library "$BUILD/apple/iphonesimulator-universal/libhev-socks5-tunnel.a" -headers "$BUILD/apple/include" \
        -library "$BUILD/apple/macosx-universal/libhev-socks5-tunnel.a" -headers "$BUILD/apple/include" \
        -output "$ROOT/ios/Frameworks/HevSocks5Tunnel.xcframework"
fi

for abi in arm64-v8a x86_64; do
    rm -f "$BUILD/android/obj/local/$abi/libwayveilhev.so"
done
"$ANDROID_NDK_HOME/ndk-build" \
    NDK_PROJECT_PATH=null \
    APP_BUILD_SCRIPT="$ROOT/native/hev/Android.mk" \
    NDK_APPLICATION_MK="$ROOT/native/hev/Application.mk" \
    NDK_OUT="$BUILD/android/obj" \
    NDK_LIBS_OUT="$ROOT/android/app/src/main/jniLibs" \
    HEV_SOURCE_DIR="$HEV" \
    APP_MODULES=wayveilhev

case "$(uname -s)" in
    Darwin) NDK_HOST=darwin-x86_64 ;;
    Linux) NDK_HOST=linux-x86_64 ;;
    *) echo "Unsupported NDK host: $(uname -s)" >&2; exit 1 ;;
esac
LLVM="$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/$NDK_HOST/bin"
for abi in arm64-v8a x86_64; do
    library="$ROOT/android/app/src/main/jniLibs/$abi/libwayveilhev.so"
    # AGP extracts release debug symbols before stripping the library for the APK.
    cp "$BUILD/android/obj/local/$abi/libwayveilhev.so" "$library"
    symbols="$("$LLVM/llvm-nm" -D "$library")"
    strings="$("$LLVM/llvm-strings" "$library")"
    if [[ "$symbols" == *JNI_OnLoad* || "$strings" == *hev/htproxy* || "$strings" == *TProxyService* ]]; then
        echo "The native library includes the upstream application JNI adapter." >&2
        exit 1
    fi
done

go install github.com/sagernet/gomobile/cmd/gomobile@v0.1.12
go install github.com/sagernet/gomobile/cmd/gobind@v0.1.12
cd "$HYSTERIA/app"
export GOWORK=off
gomobile bind -target=android/arm64,android/amd64 -androidapi=29 \
    -javapkg=com.chromvoid.core -libname=wayveilcore -trimpath \
    -ldflags='-s -w' -o "$ROOT/android/app/libs/wayveilcore.aar" ./mobile
if ! "$ANDROID_ONLY"; then
    # gomobile sets its own GOFLAGS. Pass the runtime overlay only to iOS
    # arm64 builds, leaving the installed SDK and other targets untouched.
    WAYVEIL_GO="$(command -v go)"
    export WAYVEIL_GO
    overlay="$BUILD/apple/go-ios"
    mkdir -p "$overlay"
    python3 - "$(go env GOROOT)/src/runtime" "$overlay" <<'PY'
import json, shutil, sys
from pathlib import Path

src, dst = map(Path, sys.argv[1:])
files = ["proc.go", "defs_darwin_arm64.go", "sys_darwin.go", "sys_darwin_arm64.s"]
for name in files:
    shutil.copyfile(src / name, dst / name)
changes = {str(src / name): str(dst / name) for name in files}
(dst / "overlay.json").write_text(json.dumps({"Replace": changes}))
PY
    patch -d "$overlay" -p1 -F0 < "$ROOT/native/go/ios-wakeups.patch"
    cat > "$overlay/go" <<'SH'
#!/bin/sh
if [ "$GOOS/$GOARCH/$1" = ios/arm64/build ]; then
    shift
    exec "$WAYVEIL_GO" build "-overlay=$(dirname "$0")/overlay.json" "$@"
fi
exec "$WAYVEIL_GO" "$@"
SH
    chmod +x "$overlay/go"
    PATH="$overlay:$PATH" gomobile bind -target=ios,iossimulator,macos -iosversion=16.0 -macosversion=13.0 -trimpath \
        -ldflags='-s -w' -o "$ROOT/ios/Frameworks/WayveilCore.xcframework" ./mobile
    # Fail if gomobile ever bypasses the overlay.
    core="$ROOT/ios/Frameworks/WayveilCore.xcframework/ios-arm64/WayveilCore.framework/WayveilCore"
    if ! nm -u "$core" | grep -x '_kevent64' >/dev/null; then
        echo "Missing iOS runtime kevent64 binding." >&2
        exit 1
    fi
fi
