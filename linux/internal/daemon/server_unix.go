//go:build !windows

package daemon

import (
	"errors"
	"os"
	"syscall"
)

const DefaultSocket = "/run/wayveil/wayveil.sock"

func PrepareDirectories(_, _ string) error { return nil }

func PrepareStateFiles(string) error { return nil }

func lockFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func socketAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func isSocket(_ string, info os.FileInfo) bool { return info.Mode()&os.ModeSocket != 0 }

func prepareSocketDirectory(directory string) error {
	_, statErr := os.Stat(directory)
	if err := os.MkdirAll(directory, 0755); err != nil {
		return err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return os.Chmod(directory, 0755)
	}
	return nil
}

func setSocketPermissions(path string) error { return os.Chmod(path, 0666) }
