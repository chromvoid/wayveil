//go:build !windows

// Package socketmark keeps transport sockets outside the VPN routing table.
package socketmark

import "syscall"

const Mark = 0x5756

func Control(_, _ string, connection syscall.RawConn) error {
	var markErr error
	if err := connection.Control(func(fd uintptr) { markErr = Protect(int(fd)) }); err != nil {
		return err
	}
	return markErr
}
