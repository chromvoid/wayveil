# Wayveil

Wayveil is a VPN client for Windows, Linux, Android, iOS and macOS. You need a compatible profile or invitation to connect. The hosted service and its administration tools are separate.

[Downloads and release notes](https://github.com/chromvoid/wayveil/releases) · [Support](https://link.chromvoid.com/support) · [Privacy](https://link.chromvoid.com/privacy)

## Windows

Download the x64 MSI from Releases. Compare its SHA-256 with the release checksum before running it as an administrator. The installer adds a system service and a Start menu shortcut. Uninstall through Windows Settings.

    Get-FileHash .\Wayveil-*-x64.msi -Algorithm SHA256

To build the installer, use a Mac with Docker Desktop, Python 3, Git and SSH. Set WAYVEIL_WIN_VM to an SSH destination with an elevated PowerShell shell on a disposable Windows x64 build machine. Install Visual Studio 2022 Build Tools with MSVC and Clang, MSYS2 in C:\msys64, Temurin 21 in C:\tools\jdk21 and WiX 3.14 in C:\tools\wix314.

    windows/scripts/build-msi.sh

The MSI is written to .local/windows/. Windows and Linux share the Compose UI in desktop/ and the Go service in linux/. Run the UI tests with JDK 21.

    (cd desktop && ./gradlew test)

## Linux

Build an amd64 package for Ubuntu 22.04+ or Debian 12 with Docker Buildx. Set DOCKER_CONTEXT to your Docker context if it differs from desktop-linux.

    linux/scripts/build-deb.sh
    sudo apt install ./.local/deb/wayveil_$(cat linux/VERSION)_amd64.deb

Launch Wayveil from the application menu or use the wayveil command.

## Android

Install Go 1.27.3, JDK 21, Android SDK 36 and NDK 29.0.13846066. Set ANDROID_HOME to the SDK directory.

    scripts/build-mobile-core.sh --android-only
    (cd android && ./gradlew :app:assembleDebug :app:testDebugUnitTest :app:lintDebug)

## iOS and macOS

Use the Android prerequisites above on a Mac with Xcode 27 and XcodeGen. The full core build produces both Android and Apple libraries.

    scripts/build-mobile-core.sh
    xcodegen generate --spec ios/project.yml --project ios
    open ios/Wayveil.xcodeproj

Choose Wayveil for iOS 16+ or WayveilMac for macOS 13+. Device builds require a signing team, matching bundle identifiers, Network Extension and shared Keychain entitlements. The macOS packet tunnel uses an app extension for Mac App Store distribution.

### Developer ID distribution for macOS

Use the WayveilMacDirect scheme for the separately signed app. It embeds a packet tunnel system extension. Both targets require matching Developer ID provisioning profiles with the Network Extensions capability and a shared app group. The app also needs System Extension Install. Configure your own bundle identifiers and signing team for both targets before distribution. Keep the provider identifier in AppIdentity in sync.

For a compile-only check, use a separate build directory from WayveilMac.

    xcodebuild -project ios/Wayveil.xcodeproj -scheme WayveilMacDirect -configuration Release \
      -destination 'generic/platform=macOS' -derivedDataPath .local/mac-direct CODE_SIGNING_ALLOWED=NO build

To use a signed, notarized release, move Wayveil.app to Applications before opening it. Start connections in Wayveil and approve the network extension and VPN configuration when macOS asks. This edition uses separate Keychain storage from the store app. The app sends connection details to the system extension in memory at startup, so a connection cannot start on demand from System Settings.

## Source and licenses

Run `shasum -a 256 -c SOURCE-SHA256SUMS` from the repository root to verify the snapshot. Build scripts fetch pinned dependencies, including [Hysteria](https://github.com/chromvoid/hysteria) and [HEV](https://github.com/heiher/hev-socks5-tunnel). Network access is required on a clean machine.

Wayveil's own code is [MIT licensed](LICENSE). Dependencies retain their respective licenses. See the [native notices](native/hev/LICENSE), [Android notices](android/app/src/main/assets/LICENSES.txt), [Apple notices](ios/App/Resources/ThirdPartyNotices.txt) and [Linux notices](linux/packaging/copyright). Windows includes Wintun and its license.
