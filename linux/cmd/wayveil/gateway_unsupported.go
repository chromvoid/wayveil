//go:build !linux || !cgo

package main

import (
	"context"
	"io"
	"net/netip"
)

func runFakeIP(ctx context.Context, _, _ string, _ netip.Prefix, _, _ netip.AddrPort, output io.Writer) int {
	return runGateway(ctx, gatewayArguments{}, output)
}

func runGateway(_ context.Context, _ gatewayArguments, errorOutput io.Writer) int {
	return printError(errorOutput, "gateway_unavailable", "Gateway mode requires Linux with cgo.")
}
