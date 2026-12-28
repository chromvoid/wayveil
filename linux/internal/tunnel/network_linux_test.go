//go:build linux

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type fakeNetwork struct {
	link   netlink.Link
	routes []netlink.Route
	rules  []netlink.Rule
	steps  []string
	fail   string
	t      *testing.T
}

func (f *fakeNetwork) step(name string) error {
	f.steps = append(f.steps, name)
	if f.fail == name {
		f.fail = ""
		return errors.New("injected setup failure")
	}
	return nil
}

func testNetwork(t *testing.T) (*Network, *fakeNetwork) {
	t.Helper()
	f := &fakeNetwork{t: t}
	n := &Network{dns: newLinkDNS(t.TempDir())}
	n.srcValidMark = filepath.Join(t.TempDir(), "src_valid_mark")
	if err := os.WriteFile(n.srcValidMark, []byte("0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	n.dns.connect = func(context.Context) (resolvedBus, error) { return &fakeResolved{step: f.step}, nil }
	n.ops = networkOps{
		permission: func() error { return nil },
		linkByName: func(string) (netlink.Link, error) {
			if f.link == nil {
				return nil, netlink.LinkNotFoundError{}
			}
			return f.link, nil
		},
		linkByIndex: func(int) (netlink.Link, error) { return f.link, nil },
		linkAdd: func(link netlink.Link) error {
			if err := f.step("tun"); err != nil {
				return err
			}
			file, err := os.CreateTemp(t.TempDir(), "tun")
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = file.Close() })
			link.(*netlink.Tuntap).Fds = []*os.File{file}
			link.Attrs().Index = 17
			f.link = link
			return nil
		},
		linkDel:   func(netlink.Link) error { f.steps = append(f.steps, "delete-tun"); f.link = nil; return nil },
		linkAlias: func(netlink.Link, string) error { return f.step("alias") },
		linkMTU: func(_ netlink.Link, mtu int) error {
			if mtu != 1400 {
				t.Fatalf("MTU = %d", mtu)
			}
			return f.step("mtu")
		},
		addrAdd: func(_ netlink.Link, addr *netlink.Addr) error { return f.step("addr:" + addr.String()) },
		linkUp:  func(netlink.Link) error { return f.step("up") },
		routes: func(family int, _ *netlink.Route, _ uint64) ([]netlink.Route, error) {
			return slices.DeleteFunc(slices.Clone(f.routes), func(route netlink.Route) bool { return family != netlink.FAMILY_ALL && route.Family != family }), nil
		},
		routeAdd: func(route *netlink.Route) error {
			if err := f.step(fmt.Sprintf("route:%d", route.Family)); err != nil {
				return err
			}
			f.routes = append(f.routes, *route)
			return nil
		},
		routeDel: func(route *netlink.Route) error {
			f.steps = append(f.steps, "delete-route")
			f.routes = slices.DeleteFunc(f.routes, func(candidate netlink.Route) bool {
				return candidate.Family == route.Family && candidate.Protocol == route.Protocol
			})
			return nil
		},
		rules: func(family int) ([]netlink.Rule, error) {
			return slices.DeleteFunc(slices.Clone(f.rules), func(rule netlink.Rule) bool { return rule.Family != family }), nil
		},
		ruleAdd: func(rule *netlink.Rule) error {
			if err := f.step(fmt.Sprintf("rule:%d:%d", rule.Family, rule.Priority)); err != nil {
				return err
			}
			f.rules = append(f.rules, *rule)
			return nil
		},
		ruleDel: func(rule *netlink.Rule) error {
			f.steps = append(f.steps, "delete-rule")
			f.rules = slices.DeleteFunc(f.rules, func(candidate netlink.Rule) bool {
				return candidate.Family == rule.Family && candidate.Priority == rule.Priority
			})
			return nil
		},
	}
	return n, f
}

type fakeResolved struct {
	calls   []string
	args    [][]any
	step    func(string) error
	domains []resolvedDomain
	reads   int
	closed  int
}

func (b *fakeResolved) Call(_ context.Context, method string, args ...any) error {
	b.calls = append(b.calls, method)
	b.args = append(b.args, args)
	if b.step != nil {
		return b.step(method)
	}
	return nil
}

func (b *fakeResolved) Domains(context.Context) ([]resolvedDomain, error) {
	b.reads++
	return slices.Clone(b.domains), nil
}

func (b *fakeResolved) Close() error { b.closed++; return nil }

func TestNetworkSetupRollbackAndStartupCleanup(t *testing.T) {
	setup := []string{"tun", "alias", "mtu", "addr:172.19.0.1/30", "addr:fdfe:dcba:9876::1/126", "up", "route:2", "rule:2:32764", "rule:2:32765", "route:10", "rule:10:32764", "rule:10:32765", "SetLinkDNS", "SetLinkDomains", "SetLinkDefaultRoute"}
	for _, fail := range append(slices.Clone(setup), "") {
		t.Run(fail, func(t *testing.T) {
			n, f := testNetwork(t)
			f.fail = fail
			file, err := n.Open(context.Background())
			if fail == "" {
				if err != nil || file == nil {
					t.Fatalf("Open = %v, %v", file, err)
				}
				if !reflect.DeepEqual(f.steps, setup) {
					t.Fatalf("setup order = %v", f.steps)
				}
				for _, rule := range f.rules {
					if !ownedRule(rule) {
						t.Fatalf("invalid policy rule: %+v", rule)
					}
				}
				// A fresh process owns no descriptors, but must remove the previous process's state.
				n = &Network{ops: n.ops, dns: n.dns, srcValidMark: n.srcValidMark}
				if err := n.Cleanup(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("missing injected error")
			}
			if f.link != nil || len(f.routes) != 0 || len(f.rules) != 0 || n.fd != nil {
				t.Fatalf("state survived cleanup: link=%v routes=%v rules=%v fd=%v", f.link, f.routes, f.rules, n.fd)
			}
			if err := n.Cleanup(context.Background()); err != nil {
				t.Fatalf("second cleanup: %v", err)
			}
			if mark, err := os.ReadFile(n.srcValidMark); err != nil || string(mark) != "0\n" {
				t.Fatalf("src_valid_mark survived cleanup: %q, %v", mark, err)
			}
			if len(f.steps) > 1 && fail != "" && f.steps[len(f.steps)-1] != "delete-tun" {
				t.Fatalf("TUN must be deleted last: %v", f.steps)
			}
		})
	}
}

func TestSourceValidationMarkRecovery(t *testing.T) {
	t.Run("setup failure", func(t *testing.T) {
		n, host := testNetwork(t)
		n.srcValidMark = filepath.Join(t.TempDir(), "missing")
		if _, err := n.Open(context.Background()); err == nil {
			t.Fatal("missing sysctl was ignored")
		}
		if host.link != nil || len(host.routes) != 0 || len(host.rules) != 0 || n.fd != nil {
			t.Fatalf("sysctl setup failure leaked host state: %+v", host)
		}
	})
	for _, previous := range []string{"0\n", "1\n"} {
		t.Run(previous[:1], func(t *testing.T) {
			n, _ := testNetwork(t)
			if err := os.WriteFile(n.srcValidMark, []byte(previous), 0644); err != nil {
				t.Fatal(err)
			}
			if err := n.enableSourceValidationMark(); err != nil {
				t.Fatal(err)
			}
			if mark, _ := os.ReadFile(n.srcValidMark); string(mark) != "1\n" {
				t.Fatalf("active src_valid_mark = %q", mark)
			}
			if backup, _ := os.ReadFile(n.sourceValidationBackup()); string(backup) != previous {
				t.Fatalf("saved src_valid_mark = %q", backup)
			}
			if err := n.enableSourceValidationMark(); err == nil {
				t.Fatal("overwrote the crash recovery backup")
			}
			// A new process restores the durable backup, including a previous value of one.
			restarted := &Network{dns: newLinkDNS(n.dns.stateDir), srcValidMark: n.srcValidMark}
			restarted.srcValidMark = t.TempDir()
			if err := restarted.restoreSourceValidationMark(); err == nil {
				t.Fatal("failed sysctl restoration was ignored")
			}
			if _, err := os.Stat(n.sourceValidationBackup()); err != nil {
				t.Fatalf("failed restore lost the recovery backup: %v", err)
			}
			restarted.srcValidMark = n.srcValidMark
			if err := restarted.restoreSourceValidationMark(); err != nil {
				t.Fatal(err)
			}
			if mark, _ := os.ReadFile(n.srcValidMark); string(mark) != previous {
				t.Fatalf("restored src_valid_mark = %q", mark)
			}
			if err := restarted.restoreSourceValidationMark(); err != nil {
				t.Fatal(err)
			}
		})
	}
	n, _ := testNetwork(t)
	n.netstat = filepath.Join(t.TempDir(), "netstat")
	if err := os.WriteFile(n.netstat, []byte("TcpExt: First IPReversePathFilter Last\nTcpExt: 2 7 8\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if drops, err := n.ReversePathDrops(); err != nil || drops != 7 {
		t.Fatalf("reverse-path drops = %d, %v", drops, err)
	}
}

func TestNetworkPermissionAndRoutingConflict(t *testing.T) {
	for _, disabled := range []error{unix.EACCES, unix.EAFNOSUPPORT, unix.EOPNOTSUPP} {
		t.Run("IPv6 "+disabled.Error(), func(t *testing.T) {
			n, host := testNetwork(t)
			add := n.ops.addrAdd
			n.ops.addrAdd = func(link netlink.Link, addr *netlink.Addr) error {
				if addr.IP.To4() == nil {
					return disabled
				}
				return add(link, addr)
			}
			_, err := n.Open(context.Background())
			if !errors.Is(err, ErrIPv6Disabled) || errors.Is(err, ErrPermissionDenied) {
				t.Fatalf("IPv6 unavailable was misreported: %v", err)
			}
			if host.link != nil || len(host.routes) != 0 || len(host.rules) != 0 || n.fd != nil {
				t.Fatalf("IPv6 failure leaked host state: %+v", host)
			}
		})
	}
	n, f := testNetwork(t)
	n.ops.permission = func() error { return ErrPermissionDenied }
	if _, err := n.Open(context.Background()); !errors.Is(err, ErrPermissionDenied) || len(f.steps) != 0 {
		t.Fatalf("permission result = %v, steps = %v", err, f.steps)
	}
	if !errors.Is(networkError(unix.EPERM), ErrPermissionDenied) {
		t.Fatal("EPERM did not map to permission_denied")
	}
	for _, collision := range []string{"rule", "table", "interface"} {
		t.Run(collision, func(t *testing.T) {
			n, f := testNetwork(t)
			switch collision {
			case "rule":
				f.rules = []netlink.Rule{{Family: netlink.FAMILY_V4, Priority: MainRulePriority, Table: 100}}
			case "table":
				f.routes = []netlink.Route{{Family: netlink.FAMILY_V4, Table: RouteTable, Protocol: unix.RTPROT_STATIC}}
			case "interface":
				f.link = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: InterfaceName, Index: 17}}
			}
			if _, err := n.Open(context.Background()); !errors.Is(err, ErrRoutingConflict) {
				t.Fatalf("Open = %v", err)
			}
			if err := n.Cleanup(context.Background()); !errors.Is(err, ErrRoutingConflict) {
				t.Fatalf("Cleanup = %v", err)
			}
			if len(f.steps) != 0 {
				t.Fatalf("modified another owner's state: %v", f.steps)
			}
		})
	}
}

func TestDNSResolvedConfigurationAndFallbackRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("resolved", func(t *testing.T) {
		d := newLinkDNS(t.TempDir())
		foreign := []resolvedDomain{{Index: 2, Domain: "ts.net", RouteOnly: true}, {Index: 3, Domain: "corp.example", RouteOnly: true}}
		bus := &fakeResolved{domains: append(slices.Clone(foreign), resolvedDomain{Index: 17, Domain: ".", RouteOnly: true})}
		d.connect = func(context.Context) (resolvedBus, error) { return bus, nil }
		d.resolv = filepath.Join(t.TempDir(), "must-not-touch-resolv.conf")
		if err := d.Apply(ctx, 17); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(bus.calls, []string{"SetLinkDNS", "SetLinkDomains", "SetLinkDefaultRoute"}) {
			t.Fatalf("calls = %v", bus.calls)
		}
		if bus.reads != 1 {
			t.Fatalf("resolved domain reads = %d", bus.reads)
		}
		wantArgs := [][]any{{int32(17), []dnsAddress{{unix.AF_INET, []byte{172, 19, 0, 2}}}}, {int32(17), []dnsDomain{{".", true}}}, {int32(17), true}}
		if !reflect.DeepEqual(bus.args, wantArgs) {
			t.Fatalf("DNS configuration leaks default names: %#v", bus.args)
		}
		if err := d.Restore(ctx, 17); err != nil || bus.calls[3] != "RevertLink" {
			t.Fatalf("restore = %v, calls = %v", err, bus.calls)
		}
		for _, args := range bus.args {
			if args[0] != int32(17) {
				t.Fatalf("modified another link: %v", args)
			}
		}
		if !reflect.DeepEqual(bus.domains[:2], foreign) {
			t.Fatalf("modified split-DNS domains: %v", bus.domains)
		}
		if _, err := os.Stat(d.backupPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("resolved touched resolv.conf backup: %v", err)
		}
	})
	t.Run("resolved competing root", func(t *testing.T) {
		d := newLinkDNS(t.TempDir())
		bus := &fakeResolved{domains: []resolvedDomain{{Index: 2, Domain: ".", RouteOnly: true}}}
		d.connect = func(context.Context) (resolvedBus, error) { return bus, nil }
		d.resolv = filepath.Join(t.TempDir(), "must-not-touch-resolv.conf")
		if err := d.Apply(ctx, 17); !errors.Is(err, ErrDNSConflict) {
			t.Fatalf("Apply = %v, want dns_conflict", err)
		}
		if bus.reads != 1 || len(bus.calls) != 0 || bus.closed != 1 || d.bus != nil {
			t.Fatalf("conflict changed DNS: reads=%d calls=%v closed=%d bus=%v", bus.reads, bus.calls, bus.closed, d.bus)
		}
		if _, err := os.Stat(d.backupPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("conflict touched resolv.conf backup: %v", err)
		}
	})
	t.Run("resolv.conf", func(t *testing.T) {
		d := newLinkDNS(t.TempDir())
		d.connect = func(context.Context) (resolvedBus, error) { return nil, nil }
		d.resolv = filepath.Join(t.TempDir(), "resolv.conf")
		original := []byte("search example.test\nnameserver 192.0.2.53\n")
		if err := os.WriteFile(d.resolv, original, 0644); err != nil {
			t.Fatal(err)
		}
		if err := d.Apply(ctx, 17); err != nil {
			t.Fatal(err)
		}
		if actual, _ := os.ReadFile(d.resolv); string(actual) != "nameserver 172.19.0.2\n" {
			t.Fatalf("resolver = %q", actual)
		}
		// Recreate DNS ownership as after SIGKILL; only the durable backup remains.
		restarted := newLinkDNS(d.stateDir)
		restarted.resolv, restarted.connect = d.resolv, d.connect
		if err := restarted.Restore(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if actual, _ := os.ReadFile(d.resolv); !reflect.DeepEqual(actual, original) {
			t.Fatalf("restored resolver = %q", actual)
		}
		if err := restarted.Restore(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(d.backupPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup survived restoration: %v", err)
		}
	})
}

func TestNetworkKey(t *testing.T) {
	for _, test := range []struct{ name, encapsulation, path, want string }{
		{"wlan0", "ether", "wireless", "wifi"}, {"wlx123", "ether", "phy80211", "wifi"},
		{"eth0", "ether", "", "wired"}, {"wwan0", "ether", "", "cellular"}, {"tun0", "none", "", "other"},
		{"br0", "ether", "", "wired"}, {"veth0", "ether", "", "wired"}, {"bond0", "ether", "", "wired"}, {"ip6tnl0", "tunnel6", "", "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := networkKeyFor(test.name, test.encapsulation, func(path string) bool { return test.path != "" && filepath.Base(path) == test.path })
			if got != test.want {
				t.Fatalf("network key = %s, want %s", got, test.want)
			}
		})
	}
	n, f := testNetwork(t)
	f.link = &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "eth-test", Index: 5, EncapType: "ether"}}
	f.routes = []netlink.Route{{Family: netlink.FAMILY_V4, Table: unix.RT_TABLE_MAIN, LinkIndex: 5}}
	if got := n.NetworkKey(); got != "wired" {
		t.Fatalf("default route network key = %s", got)
	}
	for _, test := range []struct {
		all, perLink int
		strict       bool
	}{{0, 1, true}, {1, 0, true}, {1, 2, false}, {0, 0, false}} {
		n.ops.rpFilter = func(name string) (int, error) {
			if name == "all" {
				return test.all, nil
			}
			return test.perLink, nil
		}
		if strict, err := n.StrictRPFilter(); err != nil || strict != test.strict {
			t.Fatalf("effective rp_filter: %+v: strict=%v err=%v", test, strict, err)
		}
	}
}

func TestNetworkChangesTrackDefaultLinkState(t *testing.T) {
	var mu sync.Mutex
	interfaces := map[int]netlink.LinkAttrs{
		1: {Index: 1, Name: "wlan0", Flags: net.FlagUp | net.FlagRunning, RawFlags: unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_LOWER_UP, OperState: netlink.OperUp},
		2: {Index: 2, Name: "eth0", Flags: net.FlagUp | net.FlagRunning, RawFlags: unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_LOWER_UP, OperState: netlink.OperUp},
	}
	mainRoutes := []netlink.Route{
		{Family: netlink.FAMILY_V4, Table: unix.RT_TABLE_MAIN, LinkIndex: 1, Priority: 100},
		{Family: netlink.FAMILY_V4, Table: unix.RT_TABLE_MAIN, LinkIndex: 3, Priority: 200},
		{Family: netlink.FAMILY_V6, Table: unix.RT_TABLE_MAIN, LinkIndex: 2, Priority: 1000},
	}
	n := &Network{ops: networkOps{
		routes: func(int, *netlink.Route, uint64) ([]netlink.Route, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(mainRoutes), nil
		},
		linkByIndex: func(index int) (netlink.Link, error) {
			mu.Lock()
			defer mu.Unlock()
			attrs, found := interfaces[index]
			if !found {
				return nil, netlink.LinkNotFoundError{}
			}
			return &netlink.Device{LinkAttrs: attrs}, nil
		},
	}}
	states, err := n.defaultLinkStates()
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 || states[1].operState != netlink.OperUp || states[2].operState != netlink.OperUp {
		t.Fatalf("active defaults = %v", states)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	routes := make(chan netlink.RouteUpdate)
	links := make(chan netlink.LinkUpdate)
	changes := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() { defer close(done); n.watchChanges(ctx, routes, links, states, changes) }()
	step := func(route *netlink.RouteUpdate, event netlink.LinkUpdate, wantChange bool) {
		t.Helper()
		if route != nil {
			select {
			case routes <- *route:
			case <-ctx.Done():
				t.Fatal("route watcher stopped")
			}
		} else {
			select {
			case links <- event:
			case <-ctx.Done():
				t.Fatal("link watcher stopped")
			}
		}
		// A second receive is a barrier: the preceding event has finished processing.
		select {
		case links <- netlink.LinkUpdate{}:
		case <-ctx.Done():
			t.Fatal("watcher did not process the event")
		}
		select {
		case <-changes:
			if !wantChange {
				t.Fatal("irrelevant link notification caused a network change")
			}
		default:
			if wantChange {
				t.Fatal("default link change was ignored")
			}
		}
	}
	partial := func(index int) netlink.LinkUpdate {
		return netlink.LinkUpdate{Link: &netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: index}}}
	}
	step(nil, partial(99), false) // Unrelated veth/bridge notifications do not touch the uplink.
	step(nil, netlink.LinkUpdate{Link: &netlink.Device{LinkAttrs: interfaces[1]}}, false)
	step(nil, partial(1), false) // IFLA_WIRELESS may omit OperState and carrier attributes.
	mu.Lock()
	attrs := interfaces[1]
	attrs.RawFlags &^= unix.IFF_LOWER_UP
	interfaces[1] = attrs
	mu.Unlock()
	step(nil, partial(1), true)
	step(nil, partial(1), false)
	mu.Lock()
	attrs.OperState = netlink.OperDown
	interfaces[1] = attrs
	mu.Unlock()
	step(nil, partial(1), true)
	mu.Lock()
	attrs.Flags &^= net.FlagUp
	interfaces[1] = attrs
	mu.Unlock()
	step(nil, partial(1), true)
	mu.Lock()
	mainRoutes[0].LinkIndex = 2
	newDefault := mainRoutes[0]
	mu.Unlock()
	step(&netlink.RouteUpdate{Route: newDefault}, netlink.LinkUpdate{}, true)
	mu.Lock()
	attrs.Flags |= net.FlagUp
	interfaces[1] = attrs
	mu.Unlock()
	step(nil, partial(1), false) // The previous uplink is no longer an active default.
	mu.Lock()
	attrs = interfaces[2]
	attrs.RawFlags &^= unix.IFF_LOWER_UP
	interfaces[2] = attrs
	mu.Unlock()
	step(nil, partial(2), true)
	cancel()
	<-done
}
