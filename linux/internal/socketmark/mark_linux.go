package socketmark

import "syscall"

func BindToDevice(fd int, name string) error {
	return syscall.SetsockoptString(fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, name)
}

func DeviceControl(name string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, connection syscall.RawConn) error {
		var bindErr error
		if err := connection.Control(func(fd uintptr) { bindErr = BindToDevice(int(fd), name) }); err != nil {
			return err
		}
		return bindErr
	}
}

func Protect(fd int) error {
	return syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_MARK, Mark)
}
