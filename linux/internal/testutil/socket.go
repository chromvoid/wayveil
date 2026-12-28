package testutil

import (
	"os"
	"runtime"
	"testing"
)

// SocketDirectory keeps Windows AF_UNIX paths below the 108-byte limit.
func SocketDirectory(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return t.TempDir()
	}
	directory, err := os.MkdirTemp("", "wv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(directory); err != nil {
			t.Error(err)
		}
	})
	return directory
}
