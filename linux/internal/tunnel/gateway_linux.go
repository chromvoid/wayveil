//go:build linux && cgo

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"wayveil/linux/internal/engine"
	"wayveil/linux/internal/fakeip"
	"wayveil/linux/internal/socketmark"
)

type GatewayOptions struct {
	Uplink      string
	Interface   string
	Address     string
	DNS         []string
	MTU         int
	MaxSessions int
	PolicySocks bool
	FastCheck   bool
	UDPMap      string
	FakeDir     string
}

type Gateway struct{ *Real }

func NewGateway(options GatewayOptions) (*Gateway, error) {
	network := &gatewayNetwork{options: options, ops: networkOps{
		permission: requireNetAdmin, linkByName: netlink.LinkByName, linkAdd: netlink.LinkAdd,
		linkMTU: netlink.LinkSetMTU, addrAdd: netlink.AddrAdd, linkUp: netlink.LinkSetUp,
	}}
	protect := func(fd int) error { return socketmark.BindToDevice(fd, options.Uplink) }
	start := engine.Start
	if options.PolicySocks {
		start = engine.StartPolicy
	}
	var policyUDP func(engine.Engine, *os.File) (packetWorker, error)
	if options.UDPMap != "" || options.FakeDir != "" {
		if !options.PolicySocks || options.MaxSessions < 1 {
			return nil, errors.New("invalid gateway UDP options")
		}
		var lookup func(netip.Addr) (netip.Addr, bool)
		if options.FakeDir != "" {
			info, err := os.Stat(options.FakeDir)
			if options.UDPMap != "" || err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
				return nil, errors.New("invalid live FakeIP directory")
			}
			start = func(config []byte, p engine.Platform) (engine.Engine, error) {
				return engine.StartFakeIP(config, p, options.FakeDir)
			}
			lookup = func(ip netip.Addr) (netip.Addr, bool) { return fakeip.Lookup(options.FakeDir, ip) }
		} else {
			routes, err := loadUDPMap(options.UDPMap)
			if err != nil {
				return nil, err
			}
			lookup = func(ip netip.Addr) (netip.Addr, bool) { target, ok := routes[ip]; return target, ok }
		}
		policyUDP = func(core engine.Engine, tun *os.File) (packetWorker, error) {
			return startGatewayUDP(core, tun, lookup, options.MaxSessions)
		}
	}
	var interval time.Duration
	if options.FastCheck {
		interval = time.Second
	}
	return &Gateway{&Real{
		checkEvery: interval, betterEvery: betterInterval,
		network: network, startCore: start, protect: protect, policySocks: options.PolicySocks, policyUDP: policyUDP,
		physicalDNS: strings.Join(options.DNS, ","), startReport: engine.LastStartReport,
		packetsFor: func(config string, fd int) (packetWorker, error) {
			return startPacketWorker(gatewayHEVConfig(config, options), fd)
		},
		permission: func() error {
			if err := requireNetAdmin(); err != nil {
				return err
			}
			if !options.PolicySocks || policyUDP != nil {
				if err := network.checkVacant(); err != nil {
					return err
				}
			}
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				return networkError(err)
			}
			defer unix.Close(fd)
			return networkError(protect(fd))
		},
		failures: make(chan error, 1), changes: make(chan struct{}, 1),
	}}, nil
}

// PolicySocksPort reports only the checked, active core. Its listener belongs
// to the engine and is replaced with it, including on an automatic node move.
func (g *Gateway) PolicySocksPort() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.policySocks || g.connected == nil || g.reconnecting || g.core == nil {
		return 0
	}
	return policyPort(g.core)
}

// gatewayHEVConfig turns off HEV's jumbo TCP segments. The gateway's TUN carries no vnet header, so without TSO
// HEV would write segments of several MSS as plain packets; the kernel then fragments them on their way to the LAN,
// and clients without IP reassembly (ESP32 lwIP) never complete a TLS handshake.
func gatewayHEVConfig(config string, options GatewayOptions) string {
	config = strings.Replace(config, "tunnel:\n", "tunnel:\n  offload:\n    jumbo: false\n", 1)
	config = strings.Replace(config, "name: wayveil0\n", "name: "+strconv.Quote(options.Interface)+"\n", 1)
	return strings.Replace(config, "max-session-count: 512\n", "max-session-count: "+strconv.Itoa(options.MaxSessions)+"\n", 1)
}

// gatewayNetwork owns only the nonpersistent TUN descriptor; the unit owns routing.
type gatewayNetwork struct {
	options GatewayOptions
	ops     networkOps
	fd      *os.File
}

func (n *gatewayNetwork) checkVacant() error {
	if _, err := n.ops.linkByName(n.options.Interface); err == nil {
		return fmt.Errorf("%w: the gateway interface is occupied", ErrRoutingConflict)
	} else {
		var missing netlink.LinkNotFoundError
		if !errors.As(err, &missing) && !errors.Is(err, unix.ENODEV) {
			return networkError(err)
		}
	}
	return nil
}

func (n *gatewayNetwork) Open(ctx context.Context) (file *os.File, result error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := n.ops.permission(); err != nil {
		return nil, err
	}
	if n.options.PolicySocks && n.options.UDPMap == "" && n.options.FakeDir == "" {
		return nil, nil
	}
	if err := n.checkVacant(); err != nil {
		return nil, err
	}
	link := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: n.options.Interface},
		Mode: netlink.TUNTAP_MODE_TUN, Flags: netlink.TUNTAP_DEFAULTS | netlink.TUNTAP_NO_PI,
		NonPersist: true, Queues: 1}
	if err := n.ops.linkAdd(link); err != nil {
		return nil, networkError(err)
	}
	if len(link.Fds) != 1 {
		for _, fd := range link.Fds {
			_ = fd.Close()
		}
		return nil, errors.New("TUN did not return a packet descriptor")
	}
	n.fd = link.Fds[0]
	defer func() {
		if result != nil {
			result = errors.Join(networkError(result), n.Cleanup(context.Background()))
		}
	}()
	if err := n.ops.linkMTU(link, n.options.MTU); err != nil {
		return nil, err
	}
	address, err := netlink.ParseAddr(n.options.Address)
	if err != nil {
		return nil, err
	}
	if err := n.ops.addrAdd(link, address); err != nil {
		return nil, err
	}
	if err := n.ops.linkUp(link); err != nil {
		return nil, err
	}
	return n.fd, ctx.Err()
}

func (n *gatewayNetwork) Cleanup(context.Context) error {
	if n.fd == nil {
		return nil
	}
	err := n.fd.Close()
	n.fd = nil
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

func (*gatewayNetwork) NetworkKey() string                               { return "gateway" }
func (*gatewayNetwork) Changes(context.Context) (<-chan struct{}, error) { return nil, nil }
func (*gatewayNetwork) ReversePathDrops() (uint64, error)                { return 0, nil }
func (*gatewayNetwork) StrictRPFilter() (bool, error)                    { return false, nil }
