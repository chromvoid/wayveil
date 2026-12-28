package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

var tunnelPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1"),
	netip.MustParsePrefix("::/1"), netip.MustParsePrefix("8000::/1"),
}

// tunnelMTU matches the mtu in the engine's HEV configuration.
const tunnelMTU = 1400

type networkOps struct {
	routes          func(uint16) ([]windows.MibIpForwardRow2, error)
	adapter         func() (*windows.MibIfRow2, error)
	interfaceByLUID func(uint64) (windows.MibIfRow2, error)
	create          func(*windows.MibIpForwardRow2) error
	delete          func(*windows.MibIpForwardRow2) error
	setMTU          func(uint64, uint32) error
	applyDNS        func(windows.GUID) error
	restoreDNS      func() error
}

type Network struct {
	ops   networkOps
	dnsMu sync.Mutex
}

func newSystemNetwork(string) *Network {
	return &Network{ops: networkOps{
		routes: winnet.Routes, adapter: winnet.WayveilInterface, interfaceByLUID: winnet.InterfaceByLUID,
		create: winnet.CreateRoute, delete: winnet.DeleteRoute, setMTU: winnet.SetMTU, applyDNS: applyTunnelDNS, restoreDNS: restoreTunnelDNS,
	}}
}

func networkError(err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.WSAEACCES) {
		return fmt.Errorf("%w: Administrator privileges are required: %v", ErrPermissionDenied, err)
	}
	return err
}

func splitRoute(route windows.MibIpForwardRow2) bool {
	if route.DestinationPrefix.PrefixLength != 1 {
		return false
	}
	address := winnet.Address(route.DestinationPrefix.Prefix)
	for _, prefix := range tunnelPrefixes {
		if prefix.Addr() == address {
			return true
		}
	}
	return false
}

func (n *Network) checkVacant(routes []windows.MibIpForwardRow2) error {
	for _, route := range routes {
		if route.DestinationPrefix.Prefix.Family != windows.AF_INET || !splitRoute(route) {
			continue
		}
		link, err := n.ops.interfaceByLUID(route.InterfaceLuid)
		if err != nil {
			return networkError(err)
		}
		if link.InterfaceGuid != winnet.WayveilGUID {
			return fmt.Errorf("%w: split default route is occupied by interface %d", ErrRoutingConflict, route.InterfaceIndex)
		}
	}
	return nil
}

// Open checks ownership before the core opens any transport socket. HEV owns the adapter.
func (n *Network) Open(ctx context.Context) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	routes, err := n.ops.routes(windows.AF_UNSPEC)
	if err != nil {
		return nil, networkError(err)
	}
	if err := n.checkVacant(routes); err != nil {
		return nil, err
	}
	return nil, nil
}

// AfterPackets installs routes only after HEV has made the adapter ready.
func (n *Network) AfterPackets(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	routes, err := n.ops.routes(windows.AF_UNSPEC)
	if err != nil {
		return networkError(err)
	}
	if err := n.checkVacant(routes); err != nil {
		return err
	}
	adapter, err := n.ops.adapter()
	if err != nil {
		return networkError(err)
	}
	if adapter == nil {
		return errors.New("The Wayveil packet adapter is unavailable.")
	}
	if err := n.ops.setMTU(adapter.InterfaceLuid, tunnelMTU); err != nil {
		return networkError(err)
	}
	for _, prefix := range tunnelPrefixes {
		if err := ctx.Err(); err != nil {
			return err
		}
		route := winnet.NewRoute(adapter.InterfaceLuid, prefix)
		if err := n.ops.create(&route); err != nil {
			return networkError(err)
		}
	}
	n.dnsMu.Lock()
	defer n.dnsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.ops.applyDNS(adapter.InterfaceGuid); err != nil {
		return networkError(err)
	}
	return ctx.Err()
}

func (n *Network) RestoreDNS() error {
	n.dnsMu.Lock()
	defer n.dnsMu.Unlock()
	return n.ops.restoreDNS()
}

// Cleanup restores DNS before removing routes, including stale state from a crashed service.
func (n *Network) Cleanup(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var failures []error
	if err := n.RestoreDNS(); err != nil {
		failures = append(failures, err)
	}
	routes, err := n.ops.routes(windows.AF_UNSPEC)
	if err != nil {
		return networkError(errors.Join(errors.Join(failures...), err))
	}
	for _, route := range routes {
		if !splitRoute(route) {
			continue
		}
		link, err := n.ops.interfaceByLUID(route.InterfaceLuid)
		if errors.Is(err, windows.ERROR_NOT_FOUND) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if link.InterfaceGuid != winnet.WayveilGUID {
			continue
		}
		if err := n.ops.delete(&route); err != nil {
			failures = append(failures, err)
		}
	}
	return networkError(errors.Join(failures...))
}

func (*Network) ReversePathDrops() (uint64, error) { return 0, nil }
func (*Network) StrictRPFilter() (bool, error)     { return false, nil }

func (*Network) NetworkKey() string {
	link, err := winnet.PhysicalInterface(windows.AF_UNSPEC)
	if err != nil {
		return "other"
	}
	return link.GUID.String() + "|" + link.Gateway.String()
}

type notificationToken struct{ id uint64 }
type networkNotification struct {
	changes chan struct{}
	wayveil uint64
}

var (
	notificationID atomic.Uint64
	notifications  sync.Map
	routeCallback  = windows.NewCallback(func(token *notificationToken, row *windows.MibIpForwardRow2, kind uint32) uintptr {
		if row != nil {
			notifyNetwork(token, row.InterfaceLuid)
		}
		return 0
	})
	interfaceCallback = windows.NewCallback(func(token *notificationToken, row *windows.MibIpInterfaceRow, kind uint32) uintptr {
		if row != nil {
			notifyNetwork(token, row.InterfaceLuid)
		}
		return 0
	})
	addressCallback = windows.NewCallback(func(token *notificationToken, row *windows.MibUnicastIpAddressRow, kind uint32) uintptr {
		if row != nil {
			notifyNetwork(token, row.InterfaceLuid)
		}
		return 0
	})
)

func notifyNetwork(token *notificationToken, luid uint64) {
	if token == nil {
		return
	}
	value, ok := notifications.Load(token.id)
	if !ok {
		return
	}
	watch := value.(*networkNotification)
	if luid == watch.wayveil {
		return
	}
	// Restart can replace the adapter while this subscription stays active.
	if row, err := winnet.InterfaceByLUID(luid); err == nil && row.InterfaceGuid == winnet.WayveilGUID {
		return
	}
	select {
	case watch.changes <- struct{}{}:
	default:
	}
}

func (n *Network) Changes(ctx context.Context) (<-chan struct{}, error) {
	adapter, err := n.ops.adapter()
	if err != nil {
		return nil, networkError(err)
	}
	watch := &networkNotification{changes: make(chan struct{}, 1)}
	if adapter != nil {
		watch.wayveil = adapter.InterfaceLuid
	}
	token := &notificationToken{id: notificationID.Add(1)}
	var pinned runtime.Pinner
	pinned.Pin(token)
	notifications.Store(token.id, watch)
	var handles []windows.Handle
	cleanup := func() {
		for _, handle := range handles {
			_ = windows.CancelMibChangeNotify2(handle)
		}
		notifications.Delete(token.id)
		pinned.Unpin()
		close(watch.changes)
	}
	for _, registration := range []struct {
		register func(uint16, uintptr, unsafe.Pointer, bool, *windows.Handle) error
		callback uintptr
	}{{windows.NotifyRouteChange2, routeCallback}, {windows.NotifyUnicastIpAddressChange, addressCallback}, {windows.NotifyIpInterfaceChange, interfaceCallback}} {
		var handle windows.Handle
		if err := registration.register(windows.AF_UNSPEC, registration.callback, unsafe.Pointer(token), false, &handle); err != nil {
			cleanup()
			return nil, networkError(err)
		}
		handles = append(handles, handle)
	}
	go func() { <-ctx.Done(); cleanup() }()
	return watch.changes, nil
}
