#!/usr/bin/env bash
# Build the native HEV DLL with MSVC-target Clang in the Windows VM.
set -euo pipefail
WINDOWS_HEV_REVISION=1711a443d72d89679c0a2044f36085358a101bc4
root="$(cd "$(dirname "$0")/../.." && pwd)"
vm="${WAYVEIL_WIN_VM:?Set WAYVEIL_WIN_VM}"
hev="$root/.local/windows/upstream/hev-socks5-tunnel"
source=https://github.com/heiher/hev-socks5-tunnel.git
if [ ! -e "$hev/.git" ]; then
    git clone -q "$source" "$hev"
fi
git -C "$hev" cat-file -e "$WINDOWS_HEV_REVISION^{commit}" 2>/dev/null || \
    git -C "$hev" fetch -q "$source" "$WINDOWS_HEV_REVISION"
git -C "$hev" checkout -q --detach "$WINDOWS_HEV_REVISION"
git -C "$hev" submodule update --init --recursive --jobs 4
mkdir -p "$root/.local/windows"
work="$(mktemp -d "$root/.local/windows/.hev-build.XXXXXX")"
remote="C:/wt-msi/$(basename "$work")"
cleanup() {
    result=$?
    trap - EXIT
    if ! ssh -o BatchMode=yes "$vm" "\$ErrorActionPreference = 'Stop'; if (Test-Path '$remote') { & cmd.exe /d /c rmdir /s /q ('\\\\?\\' + '$remote'.Replace('/', '\\')); if (\$LASTEXITCODE -ne 0) { exit \$LASTEXITCODE } }; if ((Test-Path C:/wt-msi) -and -not (Get-ChildItem C:/wt-msi -Force)) { Remove-Item C:/wt-msi }; exit 0"; then
        echo "Windows HEV cleanup failed: $remote" >&2
        result=1
    fi
    rm -rf "$work"
    exit "$result"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -p "$work/source" "$work/hev"

# Keep Windows sources and their pin independent of the Linux/mobile checkout.
git -C "$hev" archive "$WINDOWS_HEV_REVISION" | tar -xf - -C "$work/source"
while IFS= read -r path; do
    git -C "$hev/$path" archive HEAD | tar -xf - -C "$work/source/$path"
done < <(git -C "$hev" submodule foreach --quiet --recursive 'printf "%s\n" "$displaypath"')
COPYFILE_DISABLE=1 tar --no-xattrs -czf "$work/source.tar.gz" -C "$work/source" .

curl --fail --location --silent --show-error \
    https://www.wintun.net/builds/wintun-0.14.1.zip -o "$work/wintun.zip"
printf '%s  %s\n' 07c256185d6ee3652e09fa55c0b673e2624b565e02c4b9091c79ca7d2f24ef51 "$work/wintun.zip" | shasum -a 256 -c -
unzip -p "$work/wintun.zip" wintun/bin/amd64/wintun.dll > "$work/hev/wintun.dll"
unzip -p "$work/wintun.zip" wintun/LICENSE.txt > "$work/hev/LICENSE.txt"

cat > "$work/build.cmd" <<'BUILD'
@echo off
setlocal
call "C:\Program Files (x86)\Microsoft Visual Studio\2022\BuildTools\VC\Auxiliary\Build\vcvars64.bat"
if errorlevel 1 exit /b 1
set "PATH=C:\Program Files (x86)\Microsoft Visual Studio\2022\BuildTools\VC\Tools\Llvm\x64\bin;%PATH%;C:\msys64\usr\bin"
set "MSYSTEM="
set "MSYS2_ARG_CONV_EXCL=*"
cd /d %~1
mkdir hev-source
tar.exe -xzf hev-source.tar.gz -C hev-source
if errorlevel 1 exit /b 1
cd hev-source
make -j%NUMBER_OF_PROCESSORS% shared REV_ID=%2 MSYSTEM=
if errorlevel 1 exit /b 1
dumpbin /DEPENDENTS bin\hev-socks5-tunnel.dll > ..\hev-dependencies.txt
if errorlevel 1 exit /b 1
type ..\hev-dependencies.txt
findstr /i /c:"msys-" /c:"cygwin" /c:"libgcc" ..\hev-dependencies.txt > nul
if not errorlevel 1 exit /b 1
tar.exe -czf ..\hev-output.tar.gz -C bin hev-socks5-tunnel.dll
exit /b %errorlevel%
BUILD
ssh -o BatchMode=yes "$vm" "New-Item -ItemType Directory -Force '$remote' | Out-Null"
scp -q "$work/source.tar.gz" "$vm:$remote/hev-source.tar.gz"
scp -q "$work/build.cmd" "$vm:$remote/build-hev.cmd"
ssh -o BatchMode=yes "$vm" \
    "& '$remote/build-hev.cmd' '$remote' $WINDOWS_HEV_REVISION; exit \$LASTEXITCODE"
scp -q "$vm:$remote/hev-output.tar.gz" "$work/output.tar.gz"
tar -xzf "$work/output.tar.gz" -C "$work/hev"
test -s "$work/hev/hev-socks5-tunnel.dll"
rm -rf "$root/.local/windows/hev"
mv "$work/hev" "$root/.local/windows/hev"
printf 'Native Windows HEV %s ready in .local/windows/hev.\n' "$WINDOWS_HEV_REVISION"
