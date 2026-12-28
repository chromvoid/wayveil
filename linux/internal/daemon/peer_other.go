//go:build !linux && !windows

package daemon

import (
	"errors"
	"net"
)

func PeerCredentials(*net.UnixConn) (Peer, error) {
	return Peer{}, errors.New("Peer credentials require Linux.")
}
