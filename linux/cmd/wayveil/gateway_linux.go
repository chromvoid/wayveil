//go:build linux && cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os/signal"
	"syscall"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/daemon"
	"wayveil/linux/internal/fakeip"
	"wayveil/linux/internal/gateway"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/socketmark"
	"wayveil/linux/internal/tunnel"
)

func runFakeIP(ctx context.Context, dir, assignments string, subnet netip.Prefix, listen, upstream netip.AddrPort, output io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := fakeip.Run(ctx, dir, assignments, subnet, listen, upstream); err != nil {
		return printError(output, "start_failed", "Could not serve gateway FakeIP DNS.")
	}
	return 0
}

// runGatewayService runs the configured gateway; tests replace it.
var runGatewayService = gateway.Run

func runGateway(ctx context.Context, values gatewayArguments, errorOutput io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	tun, err := tunnel.NewGateway(tunnel.GatewayOptions{
		Uplink: values.uplink, Interface: values.name, Address: values.address,
		DNS: values.dns, MTU: values.mtu, MaxSessions: values.maxSessions,
		FastCheck: values.fallback.ID != "", PolicySocks: values.policySocks, UDPMap: values.udpMap, FakeDir: values.fakeDir,
	})
	if err != nil {
		return printError(errorOutput, "start_failed", "Could not configure the gateway.")
	}
	store := access.NewStore(values.stateDir)
	manager := access.NewGatewayManager(store, access.NewGatewayHTTPClient(values.uplink, values.dns), values.node, values.relay)
	resolver := access.GatewayResolver(values.uplink, values.dns)
	err = runGatewayService(ctx, gateway.Options{
		Store: store, Access: manager,
		Tunnel: tun, StatusPath: values.status, Version: Version,
		Node: values.node, Relay: values.relay, Fallback: values.fallback, Endpoints: values.endpoints, UDPRetry: values.udpRetry,
		Resolve: func(ctx context.Context, host string) ([]net.IP, error) { return resolver.LookupIP(ctx, "ip", host) },
		Latency: nodechoice.DialLatency(socketmark.DeviceControl(values.uplink)),
	})
	if errors.Is(err, gateway.ErrInvalidEndpoints) {
		return gatewayInvalidArguments(errorOutput)
	}
	if err != nil {
		fmt.Fprintf(errorOutput, "%s: Gateway stopped.\n", daemon.ErrorCode(err))
		return 1
	}
	return 0
}
