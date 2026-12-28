//go:build linux && cgo

package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"reflect"
	"testing"

	"github.com/vishvananda/netlink"
	"wayveil/linux/internal/engine"
)

func TestGatewayNetworkOwnsOnlyItsTUN(t *testing.T) {
	desktop, fake := testNetwork(t)
	network := &gatewayNetwork{ops: desktop.ops, options: GatewayOptions{Interface: "tun0", Address: "172.19.0.1/30", MTU: 1400}}
	file, err := network.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fake.link.Attrs().Name != "tun0" || !reflect.DeepEqual(fake.steps, []string{"tun", "mtu", "addr:172.19.0.1/30", "up"}) || network.NetworkKey() != "gateway" {
		t.Fatalf("unexpected gateway setup: %v, %+v", fake.steps, fake.link)
	}
	if err := network.Cleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(nil); !errors.Is(err, os.ErrClosed) || len(fake.steps) != 4 {
		t.Fatalf("cleanup must only close the owned descriptor: steps=%v, error=%v", fake.steps, err)
	}
	if _, err := network.Open(context.Background()); !errors.Is(err, ErrRoutingConflict) || len(fake.steps) != 4 {
		t.Fatalf("occupied interface was touched: steps=%v, error=%v", fake.steps, err)
	}
	fake.link = &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "tun0", Alias: "wayveil"}}
	if err := network.Cleanup(context.Background()); err != nil || len(fake.steps) != 4 {
		t.Fatalf("cleanup touched another process's interface: %v, %v", fake.steps, err)
	}
}

func TestGatewayHEVRetainsCoreSettings(t *testing.T) {
	config := "tunnel:\n  name: wayveil0\n  mtu: 1400\nsocks5:\n  port: 1234\nmisc:\n  task-stack-size: 8192\n  max-session-count: 512\n"
	got := gatewayHEVConfig(config, GatewayOptions{Interface: "tun0", MaxSessions: 2048})
	want := "tunnel:\n  offload:\n    jumbo: false\n  name: \"tun0\"\n  mtu: 1400\nsocks5:\n  port: 1234\nmisc:\n  task-stack-size: 8192\n  max-session-count: 2048\n"
	if got != want {
		t.Fatalf("HEV gateway configuration = %s", got)
	}
}

func TestGatewayRestartDistinguishesStoppedWorker(t *testing.T) {
	for _, failure := range []string{"check", "stop-packets", "start-packets"} {
		t.Run(failure, func(t *testing.T) {
			r, network, old, log := testReal(t, "")
			if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = r.Stop(context.Background()) })
			file, packets := network.file, r.packets
			nextLog := &lifecycleLog{}
			if failure == "check" {
				nextLog.fail = failure
			} else {
				log.mu.Lock()
				log.fail = failure
				log.mu.Unlock()
			}
			r.startCore = func([]byte, engine.Platform) (engine.Engine, error) {
				return &lifecycleCore{log: nextLog}, nil
			}
			err := (&Gateway{r}).Restart(context.Background(), []byte(`{"profile":{}}`))
			if err == nil || errors.Is(err, ErrPacketWorkerStopped) != (failure != "check") {
				t.Fatalf("gateway restart failure %s = %v", failure, err)
			}
			if r.core != old || network.file != file || (failure == "check" && r.packets != packets) {
				t.Fatal("failed gateway restart replaced the active core, TUN or healthy worker")
			}
		})
	}
}

type policyCore struct {
	*lifecycleCore
	port int64
}

func (c policyCore) SocksPort() int64 { return c.port }

func TestGatewayPolicyLifecycle(t *testing.T) {
	r, _, core, _ := testReal(t, "")
	r.policySocks = true
	r.network = &gatewayNetwork{options: GatewayOptions{PolicySocks: true}, ops: networkOps{permission: func() error { return nil }}}
	var port int64 = 1111
	r.startCore = func([]byte, engine.Platform) (engine.Engine, error) {
		return policyCore{core, port}, nil
	}
	g := &Gateway{r}
	ctx := context.Background()
	defer g.Stop(ctx)
	if err := g.Start(ctx, nil); err != nil || g.PolicySocksPort() != 1111 || r.tun != nil || r.packets != nil {
		t.Fatalf("unexpected policy start: %v", err)
	}
	port = 0
	if err := g.Restart(ctx, nil); err == nil || errors.Is(err, ErrPacketWorkerStopped) || g.PolicySocksPort() != 1111 {
		t.Fatalf("invalid replacement changed active listener: %v", err)
	}
	port = 2222
	if err := g.Restart(ctx, nil); err != nil || g.PolicySocksPort() != 2222 || r.tun != nil || r.packets != nil {
		t.Fatalf("unexpected policy replacement: %v", err)
	}
	if err := g.Stop(ctx); err != nil || g.PolicySocksPort() != 0 {
		t.Fatalf("listener still published after stop: %v", err)
	}
}

func TestGatewayUDPPacket(t *testing.T) {
	key := udpTuple{netip.MustParseAddrPort("192.0.2.10:30000"), netip.MustParseAddrPort("198.18.0.1:443")}
	reply := udpReply(make([]byte, 1500), key, []byte("hello"))
	got, body := parseUDP(reply)
	if got.src != key.dst || got.dst != key.src || string(body) != "hello" {
		t.Fatal("incorrect UDP reply")
	}
	reply[28] ^= 1
	if _, data := parseUDP(reply); data != nil {
		t.Fatal("accepted corrupt UDP payload")
	}
	reply[28] ^= 1
	reply[6] = 0x20
	reply[10], reply[11] = 0, 0
	sum := checksum(reply[:20], 0)
	reply[10], reply[11] = byte(sum>>8), byte(sum)
	if _, data := parseUDP(reply); data != nil {
		t.Fatal("accepted an IP fragment")
	}
}
