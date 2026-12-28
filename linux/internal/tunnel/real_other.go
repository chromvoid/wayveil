//go:build !linux && !windows

package tunnel

import "errors"

func New(string) (Tunnel, error) { return nil, errors.New("The VPN service requires Linux") }
