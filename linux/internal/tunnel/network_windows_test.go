package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

func TestWindowsRoutesOwnership(t *testing.T) {
	ctx := context.Background()
	owned := winnet.NewRoute(1, netip.MustParsePrefix("0.0.0.0/1"))
	foreign := winnet.NewRoute(2, netip.MustParsePrefix("128.0.0.0/1"))
	ordinary := winnet.NewRoute(1, netip.MustParsePrefix("172.19.0.0/30"))
	rows := []windows.MibIpForwardRow2{owned, foreign, ordinary}
	var deleted []uint64
	var created []netip.Prefix
	var events []string
	staleDNS := true
	n := &Network{ops: networkOps{
		routes: func(uint16) ([]windows.MibIpForwardRow2, error) { return rows, nil },
		adapter: func() (*windows.MibIfRow2, error) {
			return &windows.MibIfRow2{InterfaceLuid: 1, InterfaceGuid: winnet.WayveilGUID}, nil
		},
		interfaceByLUID: func(luid uint64) (windows.MibIfRow2, error) {
			guid := windows.GUID{Data1: 2}
			if luid == 1 {
				guid = winnet.WayveilGUID
			}
			return windows.MibIfRow2{InterfaceLuid: luid, InterfaceGuid: guid}, nil
		},
		create: func(row *windows.MibIpForwardRow2) error {
			events = append(events, "route")
			created = append(created, netip.PrefixFrom(winnet.Address(row.DestinationPrefix.Prefix), int(row.DestinationPrefix.PrefixLength)))
			if row.InterfaceLuid != 1 || row.Metric != 0 {
				t.Fatalf("invalid route: %+v", row)
			}
			return nil
		},
		delete: func(row *windows.MibIpForwardRow2) error {
			events = append(events, "delete-route")
			deleted = append(deleted, row.InterfaceLuid)
			return nil
		},
		setMTU: func(luid uint64, mtu uint32) error {
			if luid != 1 || mtu != 1400 {
				t.Fatalf("MTU %d on %d", mtu, luid)
			}
			events = append(events, "mtu")
			return nil
		},
		applyDNS: func(guid windows.GUID) error {
			if guid != winnet.WayveilGUID {
				t.Fatalf("DNS adapter = %v", guid)
			}
			events = append(events, "dns")
			return nil
		},
		restoreDNS: func() error {
			events = append(events, "restore-dns")
			staleDNS = false
			return nil
		},
	}}
	if _, err := n.Open(ctx); !errors.Is(err, ErrRoutingConflict) {
		t.Fatalf("conflict = %v", err)
	}
	if err := n.AfterPackets(ctx); !errors.Is(err, ErrRoutingConflict) {
		t.Fatalf("late conflict = %v", err)
	}
	if len(created) != 0 || len(deleted) != 0 {
		t.Fatal("conflict changed routes")
	}
	if err := n.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deleted, []uint64{1}) {
		t.Fatalf("cleanup deleted %v", deleted)
	}
	if staleDNS || !reflect.DeepEqual(events, []string{"restore-dns", "delete-route"}) {
		t.Fatalf("stale cleanup order = %v, DNS remains = %v", events, staleDNS)
	}
	rows = nil
	events = nil
	if _, err := n.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if len(created) != 0 {
		t.Fatal("routes installed before HEV")
	}
	if err := n.AfterPackets(ctx); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(created, tunnelPrefixes) {
		t.Fatalf("routes = %v", created)
	}
	if !reflect.DeepEqual(events, []string{"mtu", "route", "route", "route", "route", "dns"}) {
		t.Fatalf("DNS setup order = %v", events)
	}
	// Stale DNS is removed even when route enumeration fails during startup cleanup.
	events = nil
	staleDNS = true
	routeErr := errors.New("routes unavailable")
	n.ops.routes = func(uint16) ([]windows.MibIpForwardRow2, error) { return nil, routeErr }
	if err := n.Cleanup(ctx); !errors.Is(err, routeErr) {
		t.Fatalf("cleanup route error = %v", err)
	}
	if staleDNS || !reflect.DeepEqual(events, []string{"restore-dns"}) {
		t.Fatalf("DNS cleanup depends on routes: %v", events)
	}
}
