package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/apernet/hysteria/app/v2/mobile"
	"golang.org/x/sys/windows"
	"wayveil/linux/internal/winnet"
)

const (
	adapterName    = "Wayveil"
	adapterGUID    = "b0be7e15-0c39-48c0-b236-d983a7bfd952"
	adapterTimeout = 10 * time.Second
)

type core struct{ *mobile.Engine }

func (c core) HEVConfig() string {
	config := strings.Replace(c.Engine.HEVConfig(), "name: wayveil\n", "name: "+adapterName+"\n  guid: "+adapterGUID+"\n", 1)
	return strings.Replace(config, "log-file: /dev/null\n", "log-file: "+os.DevNull+"\n", 1)
}

func Start(config []byte, platform Platform) (Engine, error) {
	e, err := mobile.Start(string(config), platform)
	if err != nil {
		return nil, err
	}
	return core{e}, nil
}

var lifecycle sync.Mutex

type Packets struct {
	library       *windows.DLL
	wintun        *windows.DLL
	quit          *windows.Proc
	stats         *windows.Proc
	mu            sync.Mutex
	stopping      bool
	done          chan error
	ended         chan struct{}
	once          sync.Once
	stopErr       error
	ownsLifecycle bool
}

// StartPackets loads the installed HEV DLL beside the service executable.
// Tests can provide an explicit directory instead.
func StartPackets(config, hevDir string) (*Packets, error) {
	lifecycle.Lock()
	p, err := startPackets(config, hevDir)
	if err != nil {
		lifecycle.Unlock()
	}
	return p, err
}

func startPackets(config, hevDir string) (*Packets, error) {
	// Wintun devices follow their owning process handle. PnP may still be removing
	// the previous service's device; never mistake it for this worker's adapter.
	if err := waitPacketAdapterGone(); err != nil {
		return nil, err
	}
	if hevDir == "" {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		hevDir = filepath.Join(filepath.Dir(executable), "hev")
	}
	hevDir, err := filepath.Abs(hevDir)
	if err != nil {
		return nil, err
	}
	// HEV's own Wintun lookup searches the executable directory, not its DLL's.
	// Preloading this exact sibling also keeps its lookup independent of PATH.
	wintun, err := loadPacketDLL(filepath.Join(hevDir, "wintun.dll"))
	if err != nil {
		return nil, err
	}
	library, err := loadPacketDLL(filepath.Join(hevDir, "hev-socks5-tunnel.dll"))
	if err != nil {
		wintun.Release()
		return nil, err
	}
	entry, err := library.FindProc("hev_socks5_tunnel_main_from_str")
	if err != nil {
		library.Release()
		wintun.Release()
		return nil, err
	}
	quit, err := library.FindProc("hev_socks5_tunnel_quit")
	if err != nil {
		library.Release()
		wintun.Release()
		return nil, err
	}
	stats, err := library.FindProc("hev_socks5_tunnel_stats")
	if err != nil {
		library.Release()
		wintun.Release()
		return nil, err
	}
	p := &Packets{library: library, wintun: wintun, quit: quit, stats: stats, done: make(chan error, 1), ended: make(chan struct{})}
	go p.run(entry, config)
	timer := time.NewTimer(adapterTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.ended:
			err = <-p.done
		case <-timer.C:
			err = errors.New("The Wayveil packet adapter did not become ready within 10 seconds.")
		case <-ticker.C:
			var row *windows.MibIfRow2
			row, err = packetAdapter()
			if err == nil && row != nil && row.OperStatus == windows.IfOperStatusUp && windows.UTF16ToString(row.Alias[:]) == adapterName {
				p.ownsLifecycle = true
				return p, nil
			}
			if err == nil {
				continue
			}
		}
		return nil, errors.Join(err, p.stop())
	}
}

func loadPacketDLL(path string) (*windows.DLL, error) {
	handle, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("Load HEV dependency %s: %w", filepath.Base(path), err)
	}
	return &windows.DLL{Name: path, Handle: handle}, nil
}

func (p *Packets) run(entry *windows.Proc, config string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	text := append([]byte(config), 0)
	// The C ABI takes an unsigned 32-bit length and a signed 32-bit TUN fd.
	result, _, _ := entry.Call(uintptr(unsafe.Pointer(&text[0])), uintptr(uint32(len(config))), ^uintptr(0))
	runtime.KeepAlive(text)
	p.mu.Lock()
	var err error
	if int32(result) != 0 || !p.stopping {
		err = fmt.Errorf("HEV packet adapter returned unexpectedly with code %d.", int32(result))
	}
	p.stopErr = errors.Join(p.library.Release(), p.wintun.Release())
	p.library = nil
	p.wintun = nil
	p.mu.Unlock()
	p.done <- errors.Join(err, p.stopErr)
	close(p.done)
	close(p.ended)
}

func (p *Packets) stop() error {
	p.once.Do(func() {
		if p.ownsLifecycle {
			defer lifecycle.Unlock()
		}
		p.mu.Lock()
		p.stopping = true
		if p.library != nil {
			// SYNC_STOP in HEV also handles quit before its event loop is ready.
			p.quit.Call()
		}
		p.mu.Unlock()
		<-p.ended
		p.stopErr = errors.Join(p.stopErr, waitPacketAdapterGone())
	})
	return p.stopErr
}

func (p *Packets) Stop() error { return p.stop() }

func (p *Packets) Stats() (uint64, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.library == nil {
		return 0, 0
	}
	// size_t has pointer width; the Windows build targets amd64.
	var tx, rx uintptr
	p.stats.Call(0, uintptr(unsafe.Pointer(&tx)), 0, uintptr(unsafe.Pointer(&rx)))
	return uint64(tx), uint64(rx)
}

func (p *Packets) Done() <-chan error { return p.done }

func packetAdapter() (*windows.MibIfRow2, error) {
	return winnet.WayveilInterface()
}

func waitPacketAdapterGone() error {
	deadline := time.Now().Add(adapterTimeout)
	for {
		row, err := packetAdapter()
		if err != nil {
			return err
		}
		if row == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("The previous Wayveil packet adapter remained for 10 seconds.")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
