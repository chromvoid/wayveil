//go:build linux

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"wayveil/linux/internal/socketmark"
)

const (
	InterfaceName      = "wayveil0"
	RouteTable         = 0x5756
	MainRulePriority   = 32764
	TunnelRulePriority = 32765
	routeProtocol      = 0x57
)

type networkOps struct {
	permission  func() error
	rpFilter    func(string) (int, error)
	linkByName  func(string) (netlink.Link, error)
	linkByIndex func(int) (netlink.Link, error)
	linkAdd     func(netlink.Link) error
	linkDel     func(netlink.Link) error
	linkMTU     func(netlink.Link, int) error
	linkAlias   func(netlink.Link, string) error
	addrAdd     func(netlink.Link, *netlink.Addr) error
	linkUp      func(netlink.Link) error
	routes      func(int, *netlink.Route, uint64) ([]netlink.Route, error)
	routeAdd    func(*netlink.Route) error
	routeDel    func(*netlink.Route) error
	rules       func(int) ([]netlink.Rule, error)
	ruleAdd     func(*netlink.Rule) error
	ruleDel     func(*netlink.Rule) error
}

type Network struct {
	ops          networkOps
	dns          *linkDNS
	fd           *os.File
	srcValidMark string
	netstat      string
}

func newSystemNetwork(stateDir string) *Network {
	return &Network{
		ops: networkOps{
			permission: requireNetAdmin,
			rpFilter: func(name string) (int, error) {
				data, err := os.ReadFile(filepath.Join("/proc/sys/net/ipv4/conf", name, "rp_filter"))
				if err != nil {
					return 0, err
				}
				return strconv.Atoi(strings.TrimSpace(string(data)))
			},
			linkByName: netlink.LinkByName, linkByIndex: netlink.LinkByIndex, linkAdd: netlink.LinkAdd, linkDel: netlink.LinkDel,
			linkMTU: netlink.LinkSetMTU, linkAlias: netlink.LinkSetAlias, addrAdd: netlink.AddrAdd, linkUp: netlink.LinkSetUp,
			routes: netlink.RouteListFiltered, routeAdd: netlink.RouteAdd, routeDel: netlink.RouteDel,
			rules: netlink.RuleList, ruleAdd: netlink.RuleAdd, ruleDel: netlink.RuleDel,
		},
		dns:          newLinkDNS(stateDir),
		srcValidMark: "/proc/sys/net/ipv4/conf/all/src_valid_mark",
		netstat:      "/proc/net/netstat",
	}
}

func requireNetAdmin() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&header, &data[0]); err != nil {
		return networkError(err)
	}
	if data[unix.CAP_NET_ADMIN/32].Effective&(1<<(unix.CAP_NET_ADMIN%32)) == 0 {
		return fmt.Errorf("%w: CAP_NET_ADMIN is required", ErrPermissionDenied)
	}
	return nil
}

func networkError(err error) error {
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return fmt.Errorf("%w: CAP_NET_ADMIN is required: %v", ErrPermissionDenied, err)
	}
	return err
}

func policyRules(family int) []*netlink.Rule {
	main := netlink.NewRule()
	main.Family, main.Priority, main.Table = family, MainRulePriority, unix.RT_TABLE_MAIN
	main.SuppressPrefixlen, main.Protocol = 0, routeProtocol
	masked := netlink.NewRule()
	masked.Family, masked.Priority, masked.Table = family, TunnelRulePriority, RouteTable
	mask := uint32(0xffffffff)
	masked.Mark, masked.Mask, masked.Invert, masked.Protocol = socketmark.Mark, &mask, true, routeProtocol
	return []*netlink.Rule{main, masked}
}

func ownedRule(rule netlink.Rule) bool {
	if rule.Protocol != routeProtocol || rule.Src != nil || rule.Dst != nil || rule.IifName != "" || rule.OifName != "" || rule.IPProto != 0 || rule.Sport != nil || rule.Dport != nil || rule.UIDRange != nil {
		return false
	}
	if rule.Priority == MainRulePriority {
		return rule.Table == unix.RT_TABLE_MAIN && rule.SuppressPrefixlen == 0 && rule.Mark == 0 && !rule.Invert
	}
	return rule.Priority == TunnelRulePriority && rule.Table == RouteTable && rule.Mark == socketmark.Mark && rule.Mask != nil && *rule.Mask == 0xffffffff && rule.Invert
}

func reservedPriority(priority int) bool {
	return priority == MainRulePriority || priority == TunnelRulePriority
}

// checkVacant never replaces host policy rules or routes from another owner.
func (n *Network) checkVacant() error {
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rules, err := n.ops.rules(family)
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if reservedPriority(rule.Priority) {
				return fmt.Errorf("%w: rule priority %d is occupied", ErrRoutingConflict, rule.Priority)
			}
		}
		routes, err := n.ops.routes(family, &netlink.Route{Table: RouteTable}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		if len(routes) > 0 {
			return fmt.Errorf("%w: route table %d is occupied", ErrRoutingConflict, RouteTable)
		}
	}
	if _, err := n.ops.linkByName(InterfaceName); err == nil {
		return fmt.Errorf("%w: interface %s exists", ErrRoutingConflict, InterfaceName)
	} else {
		var missing netlink.LinkNotFoundError
		if !errors.As(err, &missing) && !errors.Is(err, unix.ENODEV) {
			return err
		}
	}
	return nil
}

// Open configures the TUN before the packet worker starts; every partial setup is reversible.
func (n *Network) Open(ctx context.Context) (file *os.File, result error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := n.ops.permission(); err != nil {
		return nil, err
	}
	if err := n.checkVacant(); err != nil {
		return nil, networkError(err)
	}
	link := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: InterfaceName, Alias: "wayveil"}, Mode: netlink.TUNTAP_MODE_TUN, Flags: netlink.TUNTAP_DEFAULTS | netlink.TUNTAP_NO_PI, NonPersist: true, Queues: 1}
	if err := n.ops.linkAdd(link); err != nil {
		return nil, networkError(err)
	}
	defer func() {
		if result != nil {
			result = errors.Join(networkError(result), n.Cleanup(context.Background()))
		}
	}()
	if len(link.Fds) != 1 {
		return nil, errors.New("TUN did not return a packet descriptor")
	}
	n.fd = link.Fds[0]
	if err := n.ops.linkAlias(link, "wayveil"); err != nil {
		return nil, err
	}
	if err := n.ops.linkMTU(link, 1400); err != nil {
		return nil, err
	}
	for _, cidr := range []string{"172.19.0.1/30", "fdfe:dcba:9876::1/126"} {
		addr, err := netlink.ParseAddr(cidr)
		if err != nil {
			return nil, err
		}
		if err := n.ops.addrAdd(link, addr); err != nil {
			if addr.IP.To4() == nil && (errors.Is(err, unix.EACCES) || errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EOPNOTSUPP)) {
				return nil, fmt.Errorf("%w: %v", ErrIPv6Disabled, err)
			}
			return nil, err
		}
	}
	if err := n.ops.linkUp(link); err != nil {
		return nil, err
	}
	if err := n.enableSourceValidationMark(); err != nil {
		return nil, err
	}
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		destination := "0.0.0.0/0"
		if family == netlink.FAMILY_V6 {
			destination = "::/0"
		}
		_, prefix, _ := net.ParseCIDR(destination)
		route := &netlink.Route{Family: family, LinkIndex: link.Attrs().Index, Dst: prefix, Table: RouteTable, Protocol: routeProtocol, Scope: netlink.SCOPE_LINK}
		if err := n.ops.routeAdd(route); err != nil {
			return nil, err
		}
		for _, rule := range policyRules(family) {
			if err := n.ops.ruleAdd(rule); err != nil {
				return nil, err
			}
		}
	}
	if err := n.dns.Apply(ctx, link.Attrs().Index); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return n.fd, nil
}

// Cleanup is also run at daemon startup. Ownership tags distinguish stale state from conflicts.
func (n *Network) Cleanup(ctx context.Context) error {
	var failures []error
	link, linkErr := n.ops.linkByName(InterfaceName)
	index := 0
	if linkErr == nil && (link.Attrs().Alias == "wayveil" || n.fd != nil) {
		index = link.Attrs().Index
	}
	if err := n.dns.Restore(ctx, index); err != nil {
		failures = append(failures, err)
	}
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rules, err := n.ops.rules(family)
		if err != nil {
			failures = append(failures, err)
		}
		for _, rule := range rules {
			if !reservedPriority(rule.Priority) {
				continue
			}
			if !ownedRule(rule) {
				failures = append(failures, fmt.Errorf("%w: rule priority %d is occupied", ErrRoutingConflict, rule.Priority))
				continue
			}
			if err := n.ops.ruleDel(&rule); err != nil && !errors.Is(err, unix.ENOENT) {
				failures = append(failures, err)
			}
		}
		routes, err := n.ops.routes(family, &netlink.Route{Table: RouteTable}, netlink.RT_FILTER_TABLE)
		if err != nil {
			failures = append(failures, err)
		}
		for _, route := range routes {
			if route.Protocol != routeProtocol {
				failures = append(failures, fmt.Errorf("%w: route table %d is occupied", ErrRoutingConflict, RouteTable))
				continue
			}
			if err := n.ops.routeDel(&route); err != nil && !errors.Is(err, unix.ESRCH) {
				failures = append(failures, err)
			}
		}
	}
	if linkErr == nil {
		if link.Attrs().Alias != "wayveil" && n.fd == nil {
			failures = append(failures, fmt.Errorf("%w: interface %s is occupied", ErrRoutingConflict, InterfaceName))
		} else if err := n.ops.linkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
			failures = append(failures, err)
		}
	} else {
		var missing netlink.LinkNotFoundError
		if !errors.As(linkErr, &missing) && !errors.Is(linkErr, unix.ENODEV) {
			failures = append(failures, linkErr)
		}
	}
	if n.fd != nil {
		if err := n.fd.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			failures = append(failures, err)
		}
		n.fd = nil
	}
	if err := n.restoreSourceValidationMark(); err != nil {
		failures = append(failures, err)
	}
	return networkError(errors.Join(failures...))
}

func (n *Network) sourceValidationBackup() string {
	return filepath.Join(n.dns.stateDir, "src_valid_mark.backup")
}

func (n *Network) enableSourceValidationMark() error {
	previous, err := os.ReadFile(n.srcValidMark)
	if err != nil {
		return err
	}
	if value := strings.TrimSpace(string(previous)); value != "0" && value != "1" {
		return errors.New("Invalid src_valid_mark value")
	}
	if err := os.MkdirAll(n.dns.stateDir, 0700); err != nil {
		return err
	}
	if _, err := os.Stat(n.sourceValidationBackup()); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return errors.New("src_valid_mark backup already exists; restore it before connecting")
		}
		return err
	}
	backup, err := os.CreateTemp(n.dns.stateDir, ".src_valid_mark-*")
	if err != nil {
		return err
	}
	defer os.Remove(backup.Name())
	if _, err = backup.Write(previous); err == nil {
		err = backup.Sync()
	}
	err = errors.Join(err, backup.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(backup.Name(), n.sourceValidationBackup()); err != nil {
		return err
	}
	if err := syncDNSDirectory(n.dns.stateDir); err != nil {
		return err
	}
	return os.WriteFile(n.srcValidMark, []byte("1\n"), 0644)
}

func (n *Network) restoreSourceValidationMark() error {
	previous, err := os.ReadFile(n.sourceValidationBackup())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if value := strings.TrimSpace(string(previous)); value != "0" && value != "1" {
		return errors.New("Invalid saved src_valid_mark value")
	}
	if err := os.WriteFile(n.srcValidMark, previous, 0644); err != nil {
		return err
	}
	if err := os.Remove(n.sourceValidationBackup()); err != nil {
		return err
	}
	return syncDNSDirectory(n.dns.stateDir)
}

// The kernel counts reverse-path-filter drops for UDP and TCP in TcpExt.
func (n *Network) ReversePathDrops() (uint64, error) {
	data, err := os.ReadFile(n.netstat)
	if err != nil {
		return 0, err
	}
	lines := strings.Split(string(data), "\n")
	for i := 0; i+1 < len(lines); i++ {
		header, values := strings.Fields(lines[i]), strings.Fields(lines[i+1])
		if len(header) != len(values) || len(header) == 0 || header[0] != "TcpExt:" || values[0] != "TcpExt:" {
			continue
		}
		for column, name := range header {
			if name == "IPReversePathFilter" {
				return strconv.ParseUint(values[column], 10, 64)
			}
		}
	}
	return 0, errors.New("The kernel does not report reverse-path-filter drops")
}

func (n *Network) StrictRPFilter() (bool, error) {
	all, err := n.ops.rpFilter("all")
	if err != nil {
		return false, err
	}
	routes, err := n.ops.routes(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return false, err
	}
	var selected *netlink.Route
	for i := range routes {
		route := &routes[i]
		if route.Dst != nil {
			ones, _ := route.Dst.Mask.Size()
			if ones != 0 {
				continue
			}
		}
		if route.LinkIndex != 0 && (selected == nil || route.Priority < selected.Priority) {
			selected = route
		}
	}
	if selected == nil {
		return false, nil
	}
	link, err := n.ops.linkByIndex(selected.LinkIndex)
	if err != nil {
		return false, err
	}
	perLink, err := n.ops.rpFilter(link.Attrs().Name)
	return max(all, perLink) == 1, err
}

func (n *Network) NetworkKey() string {
	routes, err := n.ops.routes(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return "other"
	}
	var selected *netlink.Route
	for i := range routes {
		route := &routes[i]
		if route.Dst != nil {
			ones, _ := route.Dst.Mask.Size()
			if ones != 0 {
				continue
			}
		}
		if route.LinkIndex != 0 && (selected == nil || route.Priority < selected.Priority) {
			selected = route
		}
	}
	if selected == nil {
		return "other"
	}
	link, err := n.ops.linkByIndex(selected.LinkIndex)
	if err != nil {
		return "other"
	}
	return networkKeyFor(link.Attrs().Name, link.Attrs().EncapType, func(path string) bool { _, err := os.Stat(path); return err == nil })
}

func networkKeyFor(name, encapsulation string, exists func(string) bool) string {
	if exists(filepath.Join("/sys/class/net", name, "wireless")) || exists(filepath.Join("/sys/class/net", name, "phy80211")) {
		return "wifi"
	}
	if strings.HasPrefix(name, "wwan") {
		return "cellular"
	}
	if encapsulation == "ether" {
		return "wired"
	}
	return "other"
}

type uplinkState struct {
	flags     net.Flags
	rawFlags  uint32
	operState netlink.LinkOperState
}

func stateOfUplink(link netlink.Link) uplinkState {
	attrs := link.Attrs()
	return uplinkState{
		flags:     attrs.Flags & (net.FlagUp | net.FlagRunning),
		rawFlags:  attrs.RawFlags & (unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_LOWER_UP | unix.IFF_DORMANT),
		operState: attrs.OperState,
	}
}

func isMainDefaultRoute(route netlink.Route) bool {
	if route.Table != unix.RT_TABLE_MAIN {
		return false
	}
	if route.Dst == nil {
		return true
	}
	ones, _ := route.Dst.Mask.Size()
	return ones == 0
}

func (n *Network) defaultLinkStates() (map[int]uplinkState, error) {
	routes, err := n.ops.routes(netlink.FAMILY_ALL, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, err
	}
	metrics := make(map[int]int)
	for _, route := range routes {
		if !isMainDefaultRoute(route) || route.LinkIndex == 0 {
			continue
		}
		if metric, found := metrics[route.Family]; !found || route.Priority < metric {
			metrics[route.Family] = route.Priority
		}
	}
	states := make(map[int]uplinkState)
	for _, route := range routes {
		if !isMainDefaultRoute(route) || route.LinkIndex == 0 || route.Priority != metrics[route.Family] {
			continue
		}
		if _, found := states[route.LinkIndex]; found {
			continue
		}
		link, err := n.ops.linkByIndex(route.LinkIndex)
		if err != nil {
			return nil, err
		}
		states[route.LinkIndex] = stateOfUplink(link)
	}
	return states, nil
}

func (n *Network) Changes(ctx context.Context) (<-chan struct{}, error) {
	routes := make(chan netlink.RouteUpdate, 32)
	links := make(chan netlink.LinkUpdate, 32)
	child, cancel := context.WithCancel(ctx)
	if err := netlink.RouteSubscribe(routes, child.Done()); err != nil {
		cancel()
		return nil, err
	}
	if err := netlink.LinkSubscribe(links, child.Done()); err != nil {
		cancel()
		return nil, err
	}
	states, err := n.defaultLinkStates()
	if err != nil {
		cancel()
		return nil, err
	}
	changes := make(chan struct{}, 1)
	go func() {
		defer cancel()
		n.watchChanges(child, routes, links, states, changes)
	}()
	return changes, nil
}

func (n *Network) watchChanges(ctx context.Context, routes <-chan netlink.RouteUpdate, links <-chan netlink.LinkUpdate, states map[int]uplinkState, changes chan<- struct{}) {
	defer close(changes)
	for {
		changed := false
		select {
		case <-ctx.Done():
			return
		case route, ok := <-routes:
			if !ok {
				return
			}
			if isMainDefaultRoute(route.Route) {
				if refreshed, err := n.defaultLinkStates(); err == nil {
					states = refreshed
				}
				changed = true
			}
		case event, ok := <-links:
			if !ok {
				return
			}
			if event.Link == nil {
				continue
			}
			index := event.Attrs().Index
			previous, tracked := states[index]
			if !tracked {
				continue
			}
			// Wireless notifications may omit link state attributes; query the full current state.
			link, err := n.ops.linkByIndex(index)
			if event.Header.Type == unix.RTM_DELLINK {
				delete(states, index)
				changed = true
			} else if err != nil {
				continue
			} else if current := stateOfUplink(link); current != previous {
				states[index] = current
				changed = true
			}
		}
		if changed {
			select {
			case changes <- struct{}{}:
			default:
			}
		}
	}
}
