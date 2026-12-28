//go:build linux && cgo

package engine

import (
	"strings"

	"github.com/apernet/hysteria/app/v2/mobile"
	"wayveil/hev"
)

type core struct{ *mobile.Engine }

func LastStartReport() string { return mobile.LastStartReport() }

func (c core) HEVConfig() string {
	return strings.Replace(c.Engine.HEVConfig(), "name: wayveil\n", "name: wayveil0\n", 1)
}

func Start(config []byte, platform Platform) (Engine, error) {
	e, err := mobile.Start(string(config), platform)
	if err != nil {
		return nil, err
	}
	return core{e}, nil
}

type Packets = hev.Packets

func StartPackets(config string, fd int) (*Packets, error) { return hev.Start(config, fd) }
