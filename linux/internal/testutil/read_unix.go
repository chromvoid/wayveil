//go:build !windows

package testutil

import (
	"os"
	"sync"
	"syscall"
	"testing"
)

// ReadHook runs code inside a read of a file, as a slow disk would. Arm replaces the file by a named pipe: its next
// reader waits inside the read while the hook's code runs and then reads the file's content, and the reads that
// follow find the plain file again.
type ReadHook struct {
	t       *testing.T
	path    string
	mu      sync.Mutex
	armed   bool
	stopped bool
	read    bool
	done    chan struct{}
}

// HookRead prepares a hook inside a read of the file at path.
func HookRead(t *testing.T, path string) *ReadHook {
	t.Helper()
	h := &ReadHook{t: t, path: path, done: make(chan struct{})}
	t.Cleanup(h.stop)
	return h
}

// Arm runs change inside the next read of the file, once; any goroutine may call it.
func (h *ReadHook) Arm(change func()) {
	data, err := os.ReadFile(h.path)
	if err != nil {
		h.t.Errorf("read hook: %v", err)
		return
	}
	pipe := h.path + ".pipe"
	if err = syscall.Mkfifo(pipe, 0600); err == nil {
		if err = os.Rename(pipe, h.path); err != nil {
			_ = os.Remove(pipe)
		}
	}
	if err != nil {
		h.t.Errorf("read hook: %v", err)
		return
	}
	h.mu.Lock()
	h.armed = true
	h.mu.Unlock()
	go func() {
		defer close(h.done)
		// Opening the pipe for writing waits for its reader.
		writer, err := os.OpenFile(h.path, os.O_WRONLY, 0)
		if err != nil {
			h.t.Errorf("read hook: %v", err)
			return
		}
		defer writer.Close()
		plain := h.path + ".plain"
		if err = os.WriteFile(plain, data, 0600); err == nil {
			err = os.Rename(plain, h.path)
		}
		if err != nil {
			h.t.Errorf("read hook: %v", err)
		}
		h.mu.Lock()
		stopped := h.stopped
		h.read = !stopped
		h.mu.Unlock()
		if !stopped {
			change()
		}
		_, _ = writer.Write(data)
	}()
}

// Read reports whether the hooked read has happened.
func (h *ReadHook) Read() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.read
}

// stop releases a pipe that no reader opened, without running its code.
func (h *ReadHook) stop() {
	h.mu.Lock()
	armed := h.armed
	h.stopped = true
	h.mu.Unlock()
	if !armed {
		return
	}
	if reader, err := os.OpenFile(h.path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
		<-h.done
		_ = reader.Close()
		return
	}
	<-h.done
}
