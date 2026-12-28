package tunnel

import (
	"errors"

	"golang.org/x/sys/windows"
	"wayveil/linux/internal/engine"
	"wayveil/linux/internal/socketmark"
)

func startPacketWorker(config string, _ int) (packetWorker, error) {
	return engine.StartPackets(config, "")
}

func checkPermissions() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return networkError(err)
	}
	defer token.Close()
	if !token.IsElevated() {
		return ErrPermissionDenied
	}
	return nil
}

func (r *Real) ProtectSocket(fd int64) error {
	if fd < 0 {
		return errors.New("Invalid transport socket descriptor")
	}
	return networkError(socketmark.Protect(int(fd)))
}
