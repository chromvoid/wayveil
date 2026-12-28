// Package winnet shares Windows IP Helper operations between socket protection and the tunnel.
package winnet

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

var WayveilGUID = windows.GUID{Data1: 0xb0be7e15, Data2: 0x0c39, Data3: 0x48c0, Data4: [8]byte{0xb2, 0x36, 0xd9, 0x83, 0xa7, 0xbf, 0xd9, 0x52}}

var ErrNetworkUnavailable = errors.New("The physical network is unavailable.")

var (
	ipHelper        = windows.NewLazySystemDLL("iphlpapi.dll")
	initializeRoute = ipHelper.NewProc("InitializeIpForwardEntry")
	createRoute     = ipHelper.NewProc("CreateIpForwardEntry2")
	deleteRoute     = ipHelper.NewProc("DeleteIpForwardEntry2")
	setInterface    = ipHelper.NewProc("SetIpInterfaceEntry")
)

type Interface struct {
	Index   uint32
	LUID    uint64
	GUID    windows.GUID
	Gateway netip.Addr
}

func Routes(family uint16) ([]windows.MibIpForwardRow2, error) {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(family, &table); err != nil {
		return nil, fmt.Errorf("Read IP routes: %w", err)
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))
	return append([]windows.MibIpForwardRow2(nil), table.Rows()...), nil
}

func InterfaceByLUID(luid uint64) (windows.MibIfRow2, error) {
	row := windows.MibIfRow2{InterfaceLuid: luid}
	err := windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row)
	return row, err
}

// WayveilInterface ignores retired Wintun rows retained in GetIfTable2Ex.
func WayveilInterface() (*windows.MibIfRow2, error) {
	size := uint32(15000)
	for {
		buffer := make([]byte, size)
		adapters := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		const flags = windows.GAA_FLAG_SKIP_UNICAST | windows.GAA_FLAG_SKIP_ANYCAST | windows.GAA_FLAG_SKIP_MULTICAST | windows.GAA_FLAG_SKIP_DNS_SERVER
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, adapters, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err == windows.ERROR_NO_DATA {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for adapter := adapters; adapter != nil; adapter = adapter.Next {
			row, err := InterfaceByLUID(adapter.Luid)
			if err != nil {
				return nil, err
			}
			if row.InterfaceGuid == WayveilGUID {
				return &row, nil
			}
		}
		return nil, nil
	}
}

func Address(raw windows.RawSockaddrInet) netip.Addr {
	switch raw.Family {
	case windows.AF_INET:
		return netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(&raw)).Addr)
	case windows.AF_INET6:
		return netip.AddrFrom16((*windows.RawSockaddrInet6)(unsafe.Pointer(&raw)).Addr)
	default:
		return netip.Addr{}
	}
}

func sockaddr(address netip.Addr) windows.RawSockaddrInet {
	var raw windows.RawSockaddrInet
	if address.Is4() {
		v4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(&raw))
		v4.Family, v4.Addr = windows.AF_INET, address.As4()
	} else {
		v6 := (*windows.RawSockaddrInet6)(unsafe.Pointer(&raw))
		v6.Family, v6.Addr = windows.AF_INET6, address.As16()
	}
	return raw
}

func NewRoute(luid uint64, prefix netip.Prefix) windows.MibIpForwardRow2 {
	var row windows.MibIpForwardRow2
	initializeRoute.Call(uintptr(unsafe.Pointer(&row)))
	row.InterfaceLuid = luid
	row.DestinationPrefix.Prefix = sockaddr(prefix.Addr())
	row.DestinationPrefix.PrefixLength = uint8(prefix.Bits())
	row.NextHop.Family = row.DestinationPrefix.Prefix.Family
	row.Metric = 0
	row.Protocol = windows.MIB_IPPROTO_NETMGMT
	return row
}

func CreateRoute(row *windows.MibIpForwardRow2) error {
	result, _, _ := createRoute.Call(uintptr(unsafe.Pointer(row)))
	if result != 0 {
		return fmt.Errorf("Create tunnel route: %w", windows.Errno(result))
	}
	return nil
}

// SetMTU sets the IP MTU of both families on an interface. Wintun starts at 65535, and TCP segments that large
// stall in the packet adapter's smaller stack. An interface without IPv6 is left as it is.
func SetMTU(luid uint64, mtu uint32) error {
	for _, family := range []uint16{windows.AF_INET, windows.AF_INET6} {
		row := windows.MibIpInterfaceRow{Family: family, InterfaceLuid: luid}
		if err := windows.GetIpInterfaceEntry(&row); err != nil {
			if family == windows.AF_INET6 && errors.Is(err, windows.ERROR_NOT_FOUND) {
				continue
			}
			return fmt.Errorf("Read tunnel interface: %w", err)
		}
		row.NlMtu = mtu
		// SetIpInterfaceEntry rejects IPv4 rows that carry a site prefix length.
		row.SitePrefixLength = 0
		if result, _, _ := setInterface.Call(uintptr(unsafe.Pointer(&row))); result != 0 {
			return fmt.Errorf("Set tunnel MTU: %w", windows.Errno(result))
		}
	}
	return nil
}

func DeleteRoute(row *windows.MibIpForwardRow2) error {
	result, _, _ := deleteRoute.Call(uintptr(unsafe.Pointer(row)))
	if result != 0 && windows.Errno(result) != windows.ERROR_NOT_FOUND {
		return fmt.Errorf("Delete tunnel route: %w", windows.Errno(result))
	}
	return nil
}

type interfaceFamily struct {
	luid   uint64
	family uint16
}

func selectPhysical(routes []windows.MibIpForwardRow2, interfaces map[uint64]windows.MibIfRow2, metrics map[interfaceFamily]windows.MibIpInterfaceRow, family uint16) (Interface, error) {
	var selected Interface
	var best uint64
	for _, route := range routes {
		if route.DestinationPrefix.PrefixLength != 0 || (family != windows.AF_UNSPEC && route.DestinationPrefix.Prefix.Family != family) {
			continue
		}
		link, exists := interfaces[route.InterfaceLuid]
		if !exists || link.InterfaceGuid == WayveilGUID || link.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK || link.OperStatus != windows.IfOperStatusUp {
			continue
		}
		ip, exists := metrics[interfaceFamily{route.InterfaceLuid, route.DestinationPrefix.Prefix.Family}]
		if !exists || ip.Connected == 0 || ip.DisableDefaultRoutes != 0 {
			continue
		}
		metric := uint64(route.Metric) + uint64(ip.Metric)
		if selected.Index != 0 && (metric > best || (metric == best && (route.DestinationPrefix.Prefix.Family != windows.AF_INET || selected.Gateway.Is4()))) {
			continue
		}
		selected = Interface{Index: link.InterfaceIndex, LUID: link.InterfaceLuid, GUID: link.InterfaceGuid, Gateway: Address(route.NextHop)}
		best = metric
	}
	if selected.Index == 0 {
		return Interface{}, ErrNetworkUnavailable
	}
	return selected, nil
}

func PhysicalInterface(family uint16) (Interface, error) {
	routes, err := Routes(family)
	if err != nil {
		return Interface{}, err
	}
	interfaces := make(map[uint64]windows.MibIfRow2)
	metrics := make(map[interfaceFamily]windows.MibIpInterfaceRow)
	for _, route := range routes {
		if route.DestinationPrefix.PrefixLength != 0 {
			continue
		}
		if _, found := interfaces[route.InterfaceLuid]; !found {
			row, err := InterfaceByLUID(route.InterfaceLuid)
			if err != nil {
				continue
			}
			interfaces[route.InterfaceLuid] = row
		}
		key := interfaceFamily{route.InterfaceLuid, route.DestinationPrefix.Prefix.Family}
		if _, found := metrics[key]; !found {
			row := windows.MibIpInterfaceRow{Family: key.family, InterfaceLuid: key.luid}
			if err := windows.GetIpInterfaceEntry(&row); err != nil {
				continue
			}
			metrics[key] = row
		}
	}
	return selectPhysical(routes, interfaces, metrics, family)
}

func adapterDNSServers(adapters *windows.IpAdapterAddresses, link Interface) []string {
	if link.GUID == WayveilGUID {
		return nil
	}
	for adapter := adapters; adapter != nil; adapter = adapter.Next {
		if adapter.Luid != link.LUID {
			continue
		}
		var servers []string
		for server := adapter.FirstDnsServerAddress; server != nil; server = server.Next {
			address, ok := netip.AddrFromSlice(server.Address.IP())
			if !ok {
				continue
			}
			address = address.Unmap()
			// Windows supplies deprecated site-local placeholders when IPv6 DNS is unset.
			if address.IsUnspecified() || address == netip.MustParseAddr("172.19.0.2") || netip.MustParsePrefix("fec0::/10").Contains(address) {
				continue
			}
			if address.Is6() && address.IsLinkLocalUnicast() {
				raw := (*windows.RawSockaddrInet6)(unsafe.Pointer(server.Address.Sockaddr))
				address = address.WithZone(strconv.FormatUint(uint64(raw.Scope_id), 10))
			}
			servers = append(servers, address.String())
		}
		return servers
	}
	return nil
}

// DNSServers reads the selected physical interface directly, bypassing NRPT.
func DNSServers(link Interface) ([]string, error) {
	size := uint32(15000)
	for {
		buffer := make([]byte, size)
		adapters := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		const flags = windows.GAA_FLAG_SKIP_UNICAST | windows.GAA_FLAG_SKIP_ANYCAST | windows.GAA_FLAG_SKIP_MULTICAST
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, flags, 0, adapters, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err == windows.ERROR_NO_DATA {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return adapterDNSServers(adapters, link), nil
	}
}
