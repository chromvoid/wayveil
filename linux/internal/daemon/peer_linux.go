//go:build linux

package daemon

import (
	"net"
	"syscall"
)

func PeerCredentials(conn *net.UnixConn) (Peer, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var credentials *syscall.Ucred
	var credentialErr error
	if err := raw.Control(func(fd uintptr) {
		credentials, credentialErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return Peer{}, err
	}
	if credentialErr != nil {
		return Peer{}, credentialErr
	}
	return Peer{PID: uint32(credentials.Pid), UID: credentials.Uid, GID: credentials.Gid}, nil
}
