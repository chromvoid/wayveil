module wayveil/linux

go 1.27.3

require (
	github.com/apernet/hysteria/app/v2 v2.0.0-00010101000000-000000000000
	github.com/apernet/hysteria/core/v2 v2.0.0-00010101000000-000000000000
	github.com/godbus/dbus/v5 v5.2.2
	github.com/miekg/dns v1.1.72
	github.com/vishvananda/netlink v1.3.1
	golang.org/x/net v0.59.0
	golang.org/x/sys v0.48.0
	golang.org/x/text v0.43.0
	wayveil/hev v0.0.0
)

require (
	github.com/andybalholm/brotli v1.1.0 // indirect
	github.com/apernet/hysteria/extras/v2 v2.0.0-00010101000000-000000000000 // indirect
	github.com/apernet/quic-go v0.63.1-0.20261004180939-a10df75c260c // indirect
	github.com/cloudflare/circl v1.6.3 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/juju/ratelimit v1.0.2 // indirect
	github.com/klauspost/compress v1.17.9 // indirect
	github.com/klauspost/cpuid/v2 v2.3.0 // indirect
	github.com/kr/pretty v0.3.1 // indirect
	github.com/patrickmn/go-cache v2.1.0+incompatible // indirect
	github.com/pires/go-proxyproto v0.11.0 // indirect
	github.com/quic-go/qpack v0.6.0 // indirect
	github.com/refraction-networking/utls v1.8.3-0.20260301010127-aa6edf4b11af // indirect
	github.com/stretchr/objx v0.5.3 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	github.com/txthinking/runnergroup v0.0.0-20210608031112-152c7c4432bf // indirect
	github.com/txthinking/socks5 v0.0.0-20230325130024-4230056ae301 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	github.com/xtls/reality v0.0.0-20260322125925-9234c772ba8f // indirect
	github.com/xtls/xray-core v1.260327.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.57.0 // indirect
	golang.org/x/exp v0.0.0-20250711185948-6ae5c78190dc // indirect
	golang.org/x/mod v0.41.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/tools v0.51.0 // indirect
	google.golang.org/grpc v1.79.3 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
	lukechampine.com/blake3 v1.4.1 // indirect
)

replace github.com/apernet/hysteria/app/v2 => ../.local/native/gateway-app

replace github.com/apernet/hysteria/core/v2 => ../.local/native/gateway-app/core

replace github.com/apernet/hysteria/extras/v2 => ../.local/upstream/hysteria/extras

replace github.com/xtls/xray-core => github.com/chromvoid/Xray-core v0.0.0-20261114193945-c8acf0a4a9ab

replace wayveil/hev => ../.local/native/linux-hev
