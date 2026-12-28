package daemon

import "wayveil/linux/internal/tunnel"

func newServiceTunnel(directory string) (tunnel.Tunnel, error) { return tunnel.New(directory) }
