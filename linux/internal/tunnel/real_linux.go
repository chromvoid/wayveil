//go:build linux

package tunnel

import (
	"errors"
	"math"

	"golang.org/x/sys/unix"
	"wayveil/linux/internal/engine"
	"wayveil/linux/internal/socketmark"
)

func startPacketWorker(config string, fd int) (packetWorker, error) {
	return engine.StartPackets(config, fd)
}

func checkPermissions() error {
	if err := requireNetAdmin(); err != nil {
		return err
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return networkError(err)
	}
	defer unix.Close(fd)
	return networkError(socketmark.Protect(fd))
}

func (r *Real) ProtectSocket(fd int64) error {
	if fd < 0 || fd > math.MaxInt32 {
		return errors.New("Invalid transport socket descriptor")
	}
	if r.protect != nil {
		return networkError(r.protect(int(fd)))
	}
	return networkError(socketmark.Protect(int(fd)))
}
