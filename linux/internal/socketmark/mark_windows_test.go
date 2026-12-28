package socketmark

import (
	"math/bits"
	"testing"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

func TestProtectWindowsSocket(t *testing.T) {
	var data windows.WSAData
	if err := windows.WSAStartup(0x202, &data); err != nil {
		t.Fatal(err)
	}
	defer windows.WSACleanup()
	for _, test := range []struct {
		name       string
		family     int32
		socketType int32
		protocol   int32
	}{
		{"ipv4 UDP", windows.AF_INET, windows.SOCK_DGRAM, windows.IPPROTO_UDP},
		{"dual-stack UDP", windows.AF_INET6, windows.SOCK_DGRAM, windows.IPPROTO_UDP},
		{"ipv4 TCP", windows.AF_INET, windows.SOCK_STREAM, windows.IPPROTO_TCP},
	} {
		t.Run(test.name, func(t *testing.T) {
			family := uint16(test.family)
			if family == windows.AF_INET6 {
				family = windows.AF_UNSPEC
			}
			physical, err := winnet.PhysicalInterface(family)
			if err != nil {
				t.Fatal(err)
			}
			socket, err := windows.WSASocket(test.family, test.socketType, test.protocol, nil, 0, windows.WSA_FLAG_OVERLAPPED)
			if err != nil {
				t.Fatal(err)
			}
			defer windows.Closesocket(socket)
			if test.family == windows.AF_INET6 {
				if err := windows.SetsockoptInt(socket, windows.IPPROTO_IPV6, windows.IPV6_V6ONLY, 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := Protect(int(socket)); err != nil {
				t.Fatal(err)
			}
			// getsockopt reports the selected interface in host byte order.
			index, err := windows.GetsockoptInt(socket, windows.IPPROTO_IP, unicastInterface)
			if err != nil || uint32(index) != physical.Index {
				t.Fatalf("IPv4 interface = %d, error = %v; want %d", index, err, physical.Index)
			}
			if test.family == windows.AF_INET6 {
				index, err := windows.GetsockoptInt(socket, windows.IPPROTO_IPV6, unicastInterface)
				if err != nil || uint32(index) != physical.Index {
					t.Fatalf("IPv6 interface = %d, error = %v; want %d", index, err, physical.Index)
				}
			}
			if test.socketType == windows.SOCK_DGRAM {
				index, err := windows.GetsockoptInt(socket, windows.IPPROTO_IP, windows.IP_MULTICAST_IF)
				if err != nil || bits.ReverseBytes32(uint32(index)) != physical.Index {
					t.Fatalf("IPv4 multicast interface = %d, error = %v; want %d", index, err, physical.Index)
				}
				if test.family == windows.AF_INET6 {
					index, err := windows.GetsockoptInt(socket, windows.IPPROTO_IPV6, windows.IPV6_MULTICAST_IF)
					if err != nil || uint32(index) != physical.Index {
						t.Fatalf("IPv6 multicast interface = %d, error = %v; want %d", index, err, physical.Index)
					}
				}
			}
		})
	}
}
