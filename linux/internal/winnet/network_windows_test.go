package winnet

import (
	"errors"
	"net/netip"
	"reflect"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSelectPhysical(t *testing.T) {
	links := map[uint64]windows.MibIfRow2{
		1: {InterfaceLuid: 1, InterfaceIndex: 11, InterfaceGuid: windows.GUID{Data1: 1}, OperStatus: windows.IfOperStatusUp},
		2: {InterfaceLuid: 2, InterfaceIndex: 12, InterfaceGuid: windows.GUID{Data1: 2}, OperStatus: windows.IfOperStatusUp},
		3: {InterfaceLuid: 3, InterfaceIndex: 13, InterfaceGuid: WayveilGUID, OperStatus: windows.IfOperStatusUp},
		4: {InterfaceLuid: 4, InterfaceIndex: 14, InterfaceGuid: windows.GUID{Data1: 4}, OperStatus: windows.IfOperStatusDown},
	}
	metrics := map[interfaceFamily]windows.MibIpInterfaceRow{
		{1, windows.AF_INET}:  {Metric: 30, Connected: 1},
		{2, windows.AF_INET}:  {Metric: 5, Connected: 1},
		{3, windows.AF_INET}:  {Metric: 0, Connected: 1},
		{4, windows.AF_INET}:  {Metric: 0, Connected: 1},
		{1, windows.AF_INET6}: {Metric: 5, Connected: 1},
	}
	v4a := NewRoute(1, netip.MustParsePrefix("0.0.0.0/0"))
	v4a.Metric, v4a.NextHop = 1, sockaddr(netip.MustParseAddr("192.0.2.1"))
	v4b := NewRoute(2, netip.MustParsePrefix("0.0.0.0/0"))
	v4b.Metric, v4b.NextHop = 10, sockaddr(netip.MustParseAddr("198.51.100.1"))
	v6 := NewRoute(1, netip.MustParsePrefix("::/0"))
	v6.Metric, v6.NextHop = 10, sockaddr(netip.MustParseAddr("fe80::1"))
	vpn := NewRoute(3, netip.MustParsePrefix("0.0.0.0/0"))
	down := NewRoute(4, netip.MustParsePrefix("0.0.0.0/0"))
	for _, test := range []struct {
		name    string
		routes  []windows.MibIpForwardRow2
		family  uint16
		index   uint32
		gateway string
	}{
		{"combined metrics", []windows.MibIpForwardRow2{v4a, v4b}, windows.AF_INET, 12, "198.51.100.1"},
		{"exclude Wayveil and down links", []windows.MibIpForwardRow2{vpn, down, v4a}, windows.AF_INET, 11, "192.0.2.1"},
		{"IPv6", []windows.MibIpForwardRow2{v4b, v6}, windows.AF_INET6, 11, "fe80::1"},
		{"dual stack prefers IPv4 on tie", []windows.MibIpForwardRow2{v6, v4b}, windows.AF_UNSPEC, 12, "198.51.100.1"},
		{"no physical route", []windows.MibIpForwardRow2{vpn, down}, windows.AF_INET, 0, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := selectPhysical(test.routes, links, metrics, test.family)
			if test.index == 0 {
				if !errors.Is(err, ErrNetworkUnavailable) {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil || got.Index != test.index || got.Gateway.String() != test.gateway {
				t.Fatalf("selection = %+v, %v", got, err)
			}
		})
	}
	t.Run("physical DNS", func(t *testing.T) {
		dns := func(address string) *windows.IpAdapterDnsServerAdapter {
			raw := sockaddr(netip.MustParseAddr(address))
			length := unsafe.Sizeof(windows.RawSockaddrInet4{})
			if raw.Family == windows.AF_INET6 {
				length = unsafe.Sizeof(windows.RawSockaddrInet6{})
				(*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)).Scope_id = 11
			}
			return &windows.IpAdapterDnsServerAdapter{Address: windows.SocketAddress{
				Sockaddr: (*syscall.RawSockaddrAny)(unsafe.Pointer(&raw)), SockaddrLength: int32(length),
			}}
		}
		servers := dns("192.0.2.53")
		servers.Next = dns("2001:db8::53")
		servers.Next.Next = dns("fe80::53")
		servers.Next.Next.Next = dns("172.19.0.2")
		servers.Next.Next.Next.Next = dns("fec0:0:0:ffff::1")
		adapters := &windows.IpAdapterAddresses{Luid: 3, FirstDnsServerAddress: dns("172.19.0.2"), Next: &windows.IpAdapterAddresses{
			Luid: 2, FirstDnsServerAddress: dns("198.51.100.53"), Next: &windows.IpAdapterAddresses{Luid: 1, FirstDnsServerAddress: servers},
		}}
		for _, test := range []struct {
			name string
			link Interface
			want []string
		}{
			{"selected physical interface", Interface{LUID: 1, GUID: windows.GUID{Data1: 1}}, []string{"192.0.2.53", "2001:db8::53", "fe80::53%11"}},
			{"network changed", Interface{LUID: 2, GUID: windows.GUID{Data1: 2}}, []string{"198.51.100.53"}},
			{"Wayveil excluded", Interface{LUID: 3, GUID: WayveilGUID}, nil},
			{"missing adapter", Interface{LUID: 4, GUID: windows.GUID{Data1: 4}}, nil},
		} {
			t.Run(test.name, func(t *testing.T) {
				if got := adapterDNSServers(adapters, test.link); !reflect.DeepEqual(got, test.want) {
					t.Fatalf("DNS servers = %v, want %v", got, test.want)
				}
			})
		}
	})
}
