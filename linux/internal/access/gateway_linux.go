package access

import (
	"net"
	"slices"

	"wayveil/linux/internal/socketmark"
)

func NewGatewayHTTPClient(uplink string, dns []string) *HTTPClient {
	servers := slices.Clone(dns)
	transport := protectedTransport(socketmark.DeviceControl(uplink), func() []string { return servers })
	transport.Proxy = nil
	return NewHTTPClient(transport)
}

func GatewayResolver(uplink string, dns []string) *net.Resolver {
	servers := slices.Clone(dns)
	return protectedResolver(socketmark.DeviceControl(uplink), func() []string { return servers })
}
