package socketmark

import (
	"fmt"
	"math/bits"
	"net"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

const (
	unicastInterface = 31
	protocolInfoW    = 0x2005
)

// Loopback never traverses a tunnel and cannot be sent through a physical interface.
func Control(_, address string, connection syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err == nil && net.ParseIP(host).IsLoopback() {
		return nil
	}
	var protectErr error
	if err := connection.Control(func(fd uintptr) { protectErr = Protect(int(fd)) }); err != nil {
		return err
	}
	return protectErr
}

func Protect(fd int) error {
	socket := windows.Handle(fd)
	// Unlike getsockname, SO_PROTOCOL_INFOW also works before a socket is bound.
	var protocol windows.WSAProtocolInfo
	size := int32(unsafe.Sizeof(protocol))
	if err := windows.Getsockopt(socket, windows.SOL_SOCKET, protocolInfoW, (*byte)(unsafe.Pointer(&protocol)), &size); err != nil {
		return err
	}
	family := uint16(protocol.AddressFamily)
	dualStack := false
	if family == windows.AF_INET6 {
		only, err := windows.GetsockoptInt(socket, windows.IPPROTO_IPV6, windows.IPV6_V6ONLY)
		if err != nil {
			return err
		}
		dualStack = only == 0
	} else if family != windows.AF_INET {
		return fmt.Errorf("Unsupported transport socket family: %d", family)
	}
	physicalFamily := family
	if dualStack {
		physicalFamily = windows.AF_UNSPEC
	}
	physical, err := winnet.PhysicalInterface(physicalFamily)
	if err != nil {
		return err
	}
	if family == windows.AF_INET || dualStack {
		// Windows expects the IPv4 interface index in network byte order.
		index := int(bits.ReverseBytes32(physical.Index))
		if err := windows.SetsockoptInt(socket, windows.IPPROTO_IP, unicastInterface, index); err != nil {
			return err
		}
		// Unicast binding does not constrain multicast. Local discovery traffic
		// must also leave through the uplink to avoid looping through Wayveil.
		if protocol.SocketType == windows.SOCK_DGRAM {
			if err := windows.SetsockoptInt(socket, windows.IPPROTO_IP, windows.IP_MULTICAST_IF, index); err != nil {
				return err
			}
		}
	}
	if family == windows.AF_INET6 {
		// IPV6_UNICAST_IF uses host byte order, including for dual-stack sockets.
		if err := windows.SetsockoptInt(socket, windows.IPPROTO_IPV6, unicastInterface, int(physical.Index)); err != nil {
			return err
		}
		if protocol.SocketType == windows.SOCK_DGRAM {
			return windows.SetsockoptInt(socket, windows.IPPROTO_IPV6, windows.IPV6_MULTICAST_IF, int(physical.Index))
		}
	}
	return nil
}
