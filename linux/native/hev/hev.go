//go:build linux && cgo

// Package hev links the pinned packet adapter into the daemon process.
package hev

/*
#cgo CFLAGS: -O3 -DENABLE_LIBRARY -fno-stack-clash-protection
#cgo CFLAGS: -DENABLE_STACK_OVERFLOW_DETECTION -DENABLE_IO_SPLICE_SYSCALL -DCONFIG_STACK_BACKEND=STACK_MMAP -DCONFIG_STACK_OVERFLOW_DETECTION=1 -DCONFIG_SCHED_CLOCK=CLOCK_NONE -DCONFIG_MEMALLOC_SLICE_ALIGN=16 -DCONFIG_MEMALLOC_SLICE_MAX_SIZE=4096 -DCONFIG_MEMALLOC_SLICE_MAX_COUNT=1000
#cgo CFLAGS: -DYAML_VERSION_MAJOR=0 -DYAML_VERSION_MINOR=2 -DYAML_VERSION_PATCH=5
#cgo CFLAGS: -I${SRCDIR}/../../upstream/hev-socks5-tunnel/src -I${SRCDIR}/../../upstream/hev-socks5-tunnel/src/misc -I${SRCDIR}/../../upstream/hev-socks5-tunnel/src/core/include
#cgo CFLAGS: -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/yaml/include -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/yaml/src
#cgo CFLAGS: -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/lwip/src/include -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/lwip/src/ports/include
#cgo CFLAGS: -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/hev-task-system/include -I${SRCDIR}/../../upstream/hev-socks5-tunnel/third-part/hev-task-system/src
#cgo LDFLAGS: -lpthread
#include <stdlib.h>
#include "hev-main.h"
void wayveil_hev_prepare(void);
int wayveil_hev_ready(void);
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var lifecycle sync.Mutex

type Packets struct {
	done  chan error
	ended chan struct{}
	once  sync.Once
}

// Start duplicates fd; its caller continues to own the original TUN descriptor.
func Start(config string, fd int) (*Packets, error) {
	lifecycle.Lock()
	duplicate, err := syscall.Dup(fd)
	if err != nil {
		lifecycle.Unlock()
		return nil, err
	}
	syscall.CloseOnExec(duplicate)
	C.wayveil_hev_prepare()
	p := &Packets{done: make(chan error, 1), ended: make(chan struct{})}
	go func() {
		text := C.CString(config)
		result := C.hev_socks5_tunnel_main_from_str((*C.uchar)(unsafe.Pointer(text)), C.uint(len(config)), C.int(duplicate))
		C.free(unsafe.Pointer(text))
		_ = syscall.Close(duplicate)
		var err error
		if result != 0 {
			err = fmt.Errorf("HEV packet adapter exited with code %d.", int(result))
		}
		p.done <- err
		close(p.done)
		close(p.ended)
	}()
	for C.wayveil_hev_ready() == 0 {
		select {
		case <-p.ended:
			lifecycle.Unlock()
			return nil, errors.New("HEV packet adapter failed to initialize.")
		case <-time.After(time.Millisecond):
		}
	}
	return p, nil
}

func (p *Packets) Stop() error {
	p.once.Do(func() {
		select {
		case <-p.ended:
		default:
			C.hev_socks5_tunnel_quit()
			<-p.ended
		}
		lifecycle.Unlock()
	})
	return nil
}

func (p *Packets) Stats() (tx, rx uint64) {
	var sent, received C.size_t
	C.hev_socks5_tunnel_stats(nil, &sent, nil, &received)
	return uint64(sent), uint64(received)
}

func (p *Packets) Done() <-chan error { return p.done }
