package testutil

import "testing"

// ReadHook runs code inside a read of a file through a named pipe in the file system, which Windows does not have,
// so the tests that use it are skipped there.
type ReadHook struct{}

// HookRead skips the test.
func HookRead(t *testing.T, _ string) *ReadHook {
	t.Helper()
	t.Skip("A hook inside a file read needs a named pipe in the file system.")
	return &ReadHook{}
}

func (*ReadHook) Arm(func()) {}

func (*ReadHook) Read() bool { return false }
