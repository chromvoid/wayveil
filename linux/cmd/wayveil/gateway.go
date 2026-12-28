package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"wayveil/linux/internal/access"
)

const gatewayUsage = `Usage: wayveil gateway --uplink IFACE --dns IPV4[,IPV4] --status PATH
                       [--policy-socks [--udp-map PATH | --fakeip-dir DIR]] [--state-dir DIR] [--interface NAME] [--address CIDR]
                       [--mtu N] [--udp-retry DURATION] [--max-sessions N]
                       [--node EXIT-ID] [--endpoints ID,ID | --relay RELAY-ID | --fallback-relay ID=IPV4[:PORT]]

       wayveil gateway fakeip --listen IPV4:PORT --adguard LOOPBACK:PORT
                               --pool IPV4/PREFIX --fakeip-dir DIR [--assignments FILE]

Run inside an existing network namespace. The gateway creates only its TUN;
the caller owns routes, DNS and host network settings. Requires Linux with cgo.

--policy-socks alone skips TUN and HEV. Use only in a dedicated namespace with
loopback access restricted to the policy service. Read policy_socks_port
from connected status for TCP and UDP on 127.0.0.1. Recheck after replacement.
With --udp-map, create a UDP-only TUN and send mapped FakeIP traffic through
the VPN in process. Read one FakeIP and target IPv4 per line at startup.
Use --fakeip-dir instead for live TCP and UDP bindings issued by gateway fakeip.
The DNS writer and both tunnels must share a private directory. Use a dedicated
namespace and restrict the DNS listener to trusted clients.
With --assignments, use a private tmpfs directory for live targets and a
pre-created private file on persistent storage for permanent assignments.
Start with an empty file only for a new pool. Never truncate or roll it back.

Without --node the gateway moves to another node of the catalog when its node
fails: at once when it does not start, after 45s of reconnecting (3m while the
controller is unreachable too) when it fails later. A direct transport of any
node beats a relay: it first tries the nodes in order on their direct
transports alone (whose server is the node's address, without relays or CDN
endpoints), then on their full sets. A node that fails only on its direct
transports is not paused. When none came up directly but one did on its full
set, starts and failovers skip the direct transports for 30m, or until the
tunnel runs on a direct transport again. The gateway also times a TCP
connection to port 443 of each node over the uplink. A node is notably faster
when it answers at least 40% and 50ms sooner. At start the saved node comes
first unless another node without a pause is notably faster; such a node is
paused when it does not come up directly, and a node without direct transports
never wins.
While connected, the gateway measures every 5m and moves, keeping the TUN, to a
node notably faster in 6 measurements in a row or, after 6 measurements in a
row with the tunnel on a relay or CDN endpoint, to the first node with direct
transports, once the tunnel carried under 20 KiB/s for a minute, at most once
an hour, on the target's direct transports alone. It never moves for speed
while reconnecting or with the controller unreachable.
--node ID keeps this run on node ID, on its full set of transports, and never
moves it; the choice is not saved. --endpoints limits the transports of every
node.
--node EXIT-ID --relay RELAY-ID uses only Hysteria2 through the relay listed
for that exit. The exit supplies the ticket and TLS identity. Offline startup
requires a valid cached catalog with that pair and a usable ticket for the exit.
--relay requires --node and cannot be combined with --endpoints.
--fallback-relay requires --node and a local IPv4 relay on UDP/443 or 24000-24999.
Probe direct and relayed Hysteria2 together, preferring direct access. Retry direct access at --udp-retry intervals while relayed.

Defaults: --state-dir /var/lib/wayveil-gateway --interface tun0
          --address 172.19.0.1/30 --mtu 1400 --udp-retry 30m --max-sessions 2048
`

type gatewayArguments struct {
	uplink, status, stateDir, name, address string
	node, relay                             string
	fallback                                access.Relay
	dns, endpoints                          []string
	mtu, maxSessions                        int
	udpRetry                                time.Duration
	policySocks                             bool
	udpMap, fakeDir                         string
}

// Exit and relay IDs follow the controller's node identifiers.
var gatewayNodeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

func gatewayInvalidArguments(output io.Writer) int {
	fmt.Fprintln(output, "invalid_arguments: Invalid gateway arguments. Run wayveil gateway --help for usage.")
	return 2
}

func runGatewayCLI(ctx context.Context, args []string, output, errorOutput io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(output, gatewayUsage)
		return 0
	}
	var values gatewayArguments
	if len(args) > 0 && args[0] == "fakeip" {
		flags := flag.NewFlagSet("fakeip", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		listen := flags.String("listen", "", "DNS listener")
		upstream := flags.String("adguard", "", "Local DNS filter")
		assignments := flags.String("assignments", "", "Persistent FakeIP journal")
		pool := flags.String("pool", "", "FakeIP pool")
		flags.StringVar(&values.fakeDir, "fakeip-dir", "", "Private assignment directory")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || values.fakeDir == "" {
			return gatewayInvalidArguments(errorOutput)
		}
		addr, listenErr := netip.ParseAddrPort(*listen)
		resolver, resolverErr := netip.ParseAddrPort(*upstream)
		subnet, poolErr := netip.ParsePrefix(*pool)
		if listenErr != nil || resolverErr != nil || poolErr != nil {
			return gatewayInvalidArguments(errorOutput)
		}
		return runFakeIP(ctx, values.fakeDir, *assignments, subnet, addr, resolver, errorOutput)
	}
	var dns, endpoints string
	options := flag.NewFlagSet("gateway", flag.ContinueOnError)
	options.SetOutput(io.Discard)
	options.StringVar(&values.uplink, "uplink", "", "Uplink interface")
	options.StringVar(&dns, "dns", "", "Physical IPv4 DNS servers")
	options.StringVar(&values.status, "status", "", "Status file")
	options.StringVar(&values.stateDir, "state-dir", "/var/lib/wayveil-gateway", "State directory")
	options.BoolVar(&values.policySocks, "policy-socks", false, "Serve the local policy over SOCKS5 without TUN")
	options.StringVar(&values.fakeDir, "fakeip-dir", "", "Live gateway FakeIP bindings")
	options.StringVar(&values.udpMap, "udp-map", "", "Static FakeIP bindings for the UDP TUN")
	options.StringVar(&values.name, "interface", "tun0", "TUN interface")
	options.StringVar(&values.address, "address", "172.19.0.1/30", "TUN IPv4 address")
	options.IntVar(&values.mtu, "mtu", 1400, "TUN MTU")
	options.DurationVar(&values.udpRetry, "udp-retry", 30*time.Minute, "UDP retry interval")
	options.StringVar(&endpoints, "endpoints", "", "Endpoint IDs")
	idFlag := func(name string, value *string) {
		options.Func(name, name+" ID", func(id string) error {
			if *value != "" || !gatewayNodeID.MatchString(id) {
				return errors.New("expected one valid ID")
			}
			*value = id
			return nil
		})
	}
	idFlag("node", &values.node)
	idFlag("relay", &values.relay)
	options.Func("fallback-relay", "Local fallback ID=IPV4[:PORT]", func(arg string) error {
		id, host, ok := strings.Cut(arg, "=")
		port := 443
		if addr, e := netip.ParseAddrPort(host); e == nil {
			host, port = addr.Addr().String(), int(addr.Port())
			if port != 443 && (port < 24000 || port > 24999) {
				return errors.New("invalid relay port")
			}
		}
		ip, err := netip.ParseAddr(host)
		if !ok || values.fallback.ID != "" || !gatewayNodeID.MatchString(id) || err != nil ||
			!ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return errors.New("expected one relay ID and public IPv4 address")
		}
		values.fallback = access.Relay{ID: id, Server: host, Port: port}
		return nil
	})
	options.IntVar(&values.maxSessions, "max-sessions", 2048, "Packet adapter session limit")
	if options.Parse(args) != nil || options.NArg() != 0 || values.status == "" || values.stateDir == "" ||
		!gatewayInterfaceName(values.uplink) || !gatewayInterfaceName(values.name) ||
		values.mtu < 68 || values.mtu > 65535 || values.maxSessions < 1 || values.udpRetry <= 0 {
		return gatewayInvalidArguments(errorOutput)
	}
	address, err := netip.ParsePrefix(values.address)
	if err != nil || !address.Addr().Is4() {
		return gatewayInvalidArguments(errorOutput)
	}
	for _, server := range strings.Split(dns, ",") {
		ip, err := netip.ParseAddr(server)
		if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() {
			return gatewayInvalidArguments(errorOutput)
		}
		values.dns = append(values.dns, ip.String())
	}
	endpointFlag, tunFlag, mapFlag, liveFlag := false, false, false, false
	options.Visit(func(f *flag.Flag) {
		endpointFlag = endpointFlag || f.Name == "endpoints"
		switch f.Name {
		case "fakeip-dir":
			liveFlag = true
		case "udp-map":
			mapFlag = true
		case "interface", "address", "mtu", "max-sessions":
			tunFlag = true
		}
	})
	if mapFlag && (liveFlag || values.udpMap == "") || liveFlag && values.fakeDir == "" {
		return gatewayInvalidArguments(errorOutput)
	}
	withBindings := mapFlag || liveFlag
	if withBindings && !values.policySocks || values.policySocks && !withBindings && tunFlag {
		return gatewayInvalidArguments(errorOutput)
	}
	if (!values.policySocks || withBindings) && values.uplink == values.name {
		return gatewayInvalidArguments(errorOutput)
	}
	if values.relay != "" && (values.node == "" || endpointFlag) {
		return gatewayInvalidArguments(errorOutput)
	}
	if values.fallback.ID != "" && (values.node == "" || endpointFlag || values.relay != "") {
		return gatewayInvalidArguments(errorOutput)
	}
	if endpointFlag {
		for _, id := range strings.Split(endpoints, ",") {
			if id == "" || strings.TrimSpace(id) != id {
				return gatewayInvalidArguments(errorOutput)
			}
			values.endpoints = append(values.endpoints, id)
		}
	}
	return startGateway(ctx, values, errorOutput)
}

// startGateway runs the parsed gateway; tests replace it.
var startGateway = runGateway

func gatewayInterfaceName(name string) bool {
	return name != "" && len(name) < 16 && name != "." && name != ".." && !strings.ContainsAny(name, "/:\x00 \t\r\n")
}
