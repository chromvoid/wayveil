# syntax=docker/dockerfile:1
FROM ubuntu:22.04@sha256:8a2321a92b438238f93b4346fff61bc4259c99fdd4d9b52ee86f153fee0c344f AS go-dependencies
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl gcc libc6-dev binutils imagemagick \
    && rm -rf /var/lib/apt/lists/*
# Official go.dev download checksum for go1.27.3.linux-amd64.tar.gz.
RUN curl -fL --retry 3 https://go.dev/dl/go1.27.3.linux-amd64.tar.gz -o /tmp/go.tar.gz \
    && echo '65efbc80fdc1fa2cd2631cad5b481777a68e8725f34e89f50fc6ac714e379b40  /tmp/go.tar.gz' | sha256sum -c - \
    && tar -C /usr/local -xzf /tmp/go.tar.gz && rm /tmp/go.tar.gz
ENV PATH="/usr/local/go/bin:${PATH}" GOTOOLCHAIN=local CGO_ENABLED=1
WORKDIR /repo/linux
COPY .local/upstream/hysteria /repo/.local/upstream/hysteria
COPY .local/upstream/hev-socks5-tunnel /repo/.local/upstream/hev-socks5-tunnel
COPY .local/native/gateway-app /repo/.local/native/gateway-app
COPY .local/native/linux-hev /repo/.local/native/linux-hev
COPY linux/go.mod linux/go.sum ./
RUN go mod download

FROM go-dependencies AS service
COPY linux/cmd ./cmd
COPY linux/internal ./internal
COPY linux/VERSION ./VERSION
RUN --network=none --mount=type=cache,id=wayveil-deb-go-build,target=/root/.cache/go-build <<'BUILD'
version=$(cat VERSION)
mkdir /service
go build -mod=readonly -trimpath \
    -ldflags "-s -w -X main.Version=$version -X wayveil/linux/internal/access.AppVersion=$version" \
    -o /service/wayveil ./cmd/wayveil
# Check every imported glibc version, not just the build container's libc.
objdump -T /service/wayveil | sed -n 's/.*GLIBC_\([0-9][0-9.]*\).*/\1/p' | sort -Vu > /service/glibc-versions
test -s /service/glibc-versions
while read -r required; do
    if dpkg --compare-versions "$required" gt 2.35; then
        echo "Wayveil requires GLIBC_$required, newer than GLIBC_2.35." >&2
        exit 1
    fi
done < /service/glibc-versions
echo "Highest required GLIBC version: $(tail -1 /service/glibc-versions)"

# Preserve the notices of the actual linked Go modules, including local forks.
go list -mod=readonly -deps -f '{{with .Module}}{{.Path}} {{.Dir}}{{end}}' ./cmd/wayveil | sort -u > /tmp/modules
while read -r module directory; do
    [ -n "$directory" ] || continue
    while read -r notice; do
        printf '\n========================================================================\n%s: %s\n\n' "$module" "${notice##*/}"
        # Debian supplies the full Apache-2.0 text. Keep surrounding copyright
        # and third-party notices, including BSD sections in mixed license files.
        awk '
            /^[[:space:]]*Apache License[[:space:]]*$/ {
                apache = 1
                print "Apache-2.0: see /usr/share/common-licenses/Apache-2.0."
                next
            }
            apache && /END OF TERMS AND CONDITIONS/ { apache = 0; next }
            !apache { print }
            END { if (apache) { print "Unterminated Apache license." > "/dev/stderr"; exit 1 } }
        ' "$notice"
    done < <(find "$directory" -maxdepth 1 -type f \( -iname 'LICENSE*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) | sort)
done < /tmp/modules > /service/notices
printf '\nGo standard library\n\n' >> /service/notices
cat /usr/local/go/LICENSE >> /service/notices
for component in . src/core third-part/hev-task-system third-part/lwip third-part/yaml; do
    printf '\nHEV: %s\n\n' "$component" >> /service/notices
    cat "/repo/.local/upstream/hev-socks5-tunnel/$component/LICENSE" >> /service/notices
done
# Native files also carry individual BSD copyright notices beyond LICENSE.
while read -r source; do
    notice=$(awk '
        /\/\*/ && !comment { comment = 1; block = "" }
        comment { block = block $0 "\n" }
        comment && /\*\// { if (block ~ /[Cc]opyright/) printf "%s", block; comment = 0 }
    ' "$source")
    if [ -n "$notice" ]; then
        printf '\nHEV source notice: %s\n%s\n' "${source#/repo/.local/upstream/hev-socks5-tunnel/}" "$notice" >> /service/notices
    fi
done < <(find /repo/.local/upstream/hev-socks5-tunnel/{src,third-part/hev-task-system,third-part/lwip,third-part/yaml} \
    -type f \( -name '*.c' -o -name '*.h' -o -name '*.S' \) | sort)
BUILD

FROM eclipse-temurin:21-jdk-jammy@sha256:d378c0bb8ab3f2a09ce0a22a3876e7c64ef4fcfcefbd9b6d60638f5858ae8985 AS desktop-dependencies
WORKDIR /repo/desktop
COPY desktop ./
COPY linux/VERSION /repo/linux/VERSION
COPY android/app/src/main/assets/portal.agsl /repo/android/app/src/main/assets/portal.agsl
COPY android/app/src/main/res/drawable /repo/android/app/src/main/res/drawable
COPY ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png /repo/ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png
# Resolve the compiler, runtime jars and Compose packaging resources online.
RUN --mount=type=cache,id=wayveil-deb-gradle,target=/root/.gradle \
    ./gradlew --no-daemon checkRuntime packageUberJarForCurrentOS unpackDefaultComposeDesktopJvmApplicationResources

FROM desktop-dependencies AS desktop
RUN --network=none --mount=type=cache,id=wayveil-deb-gradle,target=/root/.gradle \
    ./gradlew --no-daemon --offline createDistributable

FROM go-dependencies AS package
COPY --from=service /service /service
COPY --from=desktop /repo/desktop/build/compose/binaries/main/app/Wayveil /package/opt/wayveil
COPY linux/packaging /metadata
COPY linux/VERSION /version
COPY ios/App/Resources/Assets.xcassets/AppIcon.appiconset/Icon1024.png /icon.png
RUN --network=none <<'PACKAGE'
version=$(cat /version)
mkdir -p /package/DEBIAN /package/usr/bin /package/usr/share/applications \
    /package/usr/share/doc/wayveil /package/usr/lib/systemd/system \
    /package/usr/share/lintian/overrides /out
# jpackage preserves the upstream ELF symbols and read-only legal-file modes.
while IFS= read -r -d '' bundle_file; do
    chmod u+w "$bundle_file"
    if readelf -h "$bundle_file" >/dev/null 2>&1; then
        strip --strip-unneeded "$bundle_file"
    fi
done < <(find /package/opt/wayveil -type f -print0)
find /package/opt/wayveil -type f -name '*.so' -exec chmod 0644 {} +
# Keep Skiko's native-library checksum consistent after stripping its symbols.
sha256sum /package/opt/wayveil/lib/app/libskiko-linux-x64.so \
    | awk '{printf "%s", $1}' > /package/opt/wayveil/lib/app/libskiko-linux-x64.so.sha256
install -m 0755 /service/wayveil /package/usr/bin/wayveil
ln -s /opt/wayveil/bin/Wayveil /package/usr/bin/wayveil-app
install -m 0644 /metadata/wayveil.service /package/usr/lib/systemd/system/wayveil.service
install -m 0644 /metadata/app.wayveil.Wayveil.desktop /package/usr/share/applications/
install -m 0644 /metadata/copyright /package/usr/share/doc/wayveil/copyright
cat /service/notices >> /package/usr/share/doc/wayveil/copyright
install -m 0644 /metadata/lintian-overrides /package/usr/share/lintian/overrides/wayveil
for size in 48 128 256 512; do
    directory="/package/usr/share/icons/hicolor/${size}x${size}/apps"
    mkdir -p "$directory"
    convert /icon.png -resize "${size}x${size}" "$directory/app.wayveil.Wayveil.png"
done
for script in postinst prerm postrm; do
    install -m 0755 "/metadata/$script" "/package/DEBIAN/$script"
done
printf 'wayveil (%s) unstable; urgency=medium\n\n  * Package the Linux service and desktop application.\n\n -- ChromVoid <legal@chromvoid.com>  Sun, 01 Nov 2026 00:00:00 +0000\n' "$version" \
    | gzip -n -9 > /package/usr/share/doc/wayveil/changelog.gz
installed_size=$(du -sk /package | cut -f1)
sed -e "s/@VERSION@/$version/g" -e "s/@INSTALLED_SIZE@/$installed_size/g" /metadata/control.in > /package/DEBIAN/control
find /package -type d -exec chmod 0755 {} +
# Debian 12's lintian accepts the traditional xz archive members.
dpkg-deb -Zxz --root-owner-group --build /package "/out/wayveil_${version}_amd64.deb"
PACKAGE

FROM scratch AS deb
COPY --from=package /out/ /
