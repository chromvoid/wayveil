//go:build !windows && (!linux || !cgo)

package engine

import "errors"

var errUnsupported = errors.New("The VPN packet adapter requires Linux with cgo enabled.")

func Start([]byte, Platform) (Engine, error) { return nil, errUnsupported }

type Packets struct{}

func StartPackets(string, int) (*Packets, error) { return nil, errUnsupported }
func (*Packets) Stop() error                     { return nil }
func (*Packets) Stats() (uint64, uint64)         { return 0, 0 }
func (*Packets) Done() <-chan error              { return nil }
