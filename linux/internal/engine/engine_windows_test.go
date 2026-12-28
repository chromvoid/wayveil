//go:build windows

package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apernet/hysteria/app/v2/mobile"
)

func TestWindowsPackets(t *testing.T) {
	hevDir := os.Getenv("WAYVEIL_HEV_DIR")
	if hevDir == "" {
		t.Skip("Requires the elevated Windows VM runner and WAYVEIL_HEV_DIR.")
	}
	base := new(mobile.Engine)
	config := (core{base}).HEVConfig()
	if orphanDir := os.Getenv("WAYVEIL_PACKET_ORPHAN"); orphanDir != "" {
		packets, err := StartPackets(packetTestConfig(t, config, orphanDir), hevDir)
		if err != nil {
			t.Fatal(err)
		}
		defer packets.Stop()
		if err := os.WriteFile(filepath.Join(orphanDir, "ready"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Second)
		}
	}
	want := strings.Replace(base.HEVConfig(), "name: wayveil\n", "name: Wayveil\n  guid: b0be7e15-0c39-48c0-b236-d983a7bfd952\n", 1)
	want = strings.Replace(want, "log-file: /dev/null", "log-file: NUL", 1)
	if config != want {
		t.Fatalf("Windows HEV configuration = %q, want %q", config, want)
	}

	for cycle := 1; cycle <= 2; cycle++ {
		if !t.Run(fmt.Sprintf("start-stop %d", cycle), func(t *testing.T) {
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			cycleConfig := strings.Replace(config, "port: 0\n", fmt.Sprintf("port: %d\n", listener.Addr().(*net.TCPAddr).Port), 1)
			state := t.TempDir()
			packets, err := StartPackets(packetTestConfig(t, cycleConfig, state), hevDir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := packets.Stop(); err != nil {
					t.Errorf("Stop HEV: %v", err)
				}
			}()
			adapter, err := packetAdapter()
			if err != nil || adapter == nil {
				t.Fatalf("Find the fixed adapter GUID: adapter=%v, error=%v", adapter, err)
			}
			iface, err := net.InterfaceByName("Wayveil")
			if err != nil {
				t.Fatal(err)
			}
			addresses, err := iface.Addrs()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, address := range addresses {
				ip, _, _ := net.ParseCIDR(address.String())
				found = found || ip.Equal(net.ParseIP("172.19.0.1"))
			}
			if !found || iface.Flags&net.FlagUp == 0 {
				t.Fatalf("Adapter state: flags=%s, addresses=%v", iface.Flags, addresses)
			}
			powershell(t, fmt.Sprintf("$deadline = (Get-Date).AddSeconds(10); do { $address = Get-NetIPAddress -InterfaceIndex %d -IPAddress '172.19.0.1' -ErrorAction SilentlyContinue; if ($address.AddressState -eq 'Preferred') { break }; Start-Sleep -Milliseconds 50 } while ((Get-Date) -lt $deadline); if ($address.AddressState -ne 'Preferred') { throw 'The adapter IPv4 address did not become usable.' }", iface.Index))
			// HEV assigns a /32, so the test needs only this destination's on-link route.
			powershell(t, fmt.Sprintf("New-NetRoute -DestinationPrefix '172.19.0.2/32' -InterfaceIndex %d -NextHop '0.0.0.0' -PolicyStore ActiveStore -ErrorAction Stop | Out-Null", iface.Index))
			removeRoute := fmt.Sprintf("$route = Get-NetRoute -DestinationPrefix '172.19.0.2/32' -InterfaceIndex %d -ErrorAction SilentlyContinue; if ($route) { $route | Remove-NetRoute -Confirm:$false -ErrorAction Stop }; exit 0", iface.Index)
			defer powershell(t, removeRoute)
			served := make(chan error, 1)
			go func() { served <- servePacketSOCKS(listener) }()
			conn, err := net.DialTimeout("tcp4", "172.19.0.2:18080", 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			payload := []byte("wayveil-packet-tunnel")
			_, err = conn.Write(payload)
			if err == nil {
				reply := make([]byte, len(payload))
				_, err = io.ReadFull(conn, reply)
				if err == nil && !bytes.Equal(reply, payload) {
					err = fmt.Errorf("Echo = %q, want %q", reply, payload)
				}
			}
			conn.Close()
			if err != nil {
				var serverErr error
				select {
				case serverErr = <-served:
				case <-time.After(200 * time.Millisecond):
					serverErr = fmt.Errorf("The SOCKS handler has not returned")
				}
				t.Fatalf("TCP echo: %v; SOCKS: %v", err, serverErr)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			tx, rx := packets.Stats()
			t.Logf("Packet traffic: tx=%d bytes, rx=%d bytes", tx, rx)
			if tx == 0 || rx == 0 {
				t.Fatalf("Packet traffic counters = %d, %d; both must include tunneled TCP traffic", tx, rx)
			}
			powershell(t, removeRoute)
			if err := packets.Stop(); err != nil {
				t.Fatal(err)
			}
			assertPacketAdapterGone(t)
		}) {
			return
		}
	}
	t.Run("recreate after owner termination", func(t *testing.T) {
		state := t.TempDir()
		child := exec.Command(os.Args[0], "-test.run=^TestWindowsPackets$")
		child.Env = append(os.Environ(), "WAYVEIL_PACKET_ORPHAN="+state)
		var output bytes.Buffer
		child.Stdout, child.Stderr = &output, &output
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = child.Process.Kill()
			_ = child.Wait()
		}()
		deadline := time.Now().Add(adapterTimeout)
		for {
			if _, err := os.Stat(filepath.Join(state, "ready")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				_ = child.Process.Kill()
				_ = child.Wait()
				t.Fatalf("The adapter owner did not become ready: %s", &output)
			}
			time.Sleep(50 * time.Millisecond)
		}
		type started struct {
			packets *Packets
			err     error
		}
		done := make(chan started, 1)
		go func() {
			packets, err := StartPackets(packetTestConfig(t, config, t.TempDir()), hevDir)
			done <- started{packets, err}
		}()
		select {
		case result := <-done:
			if result.packets != nil {
				_ = child.Process.Kill()
				_ = child.Wait()
				_ = result.packets.Stop()
			}
			t.Fatalf("StartPackets accepted the previous owner's adapter: %v", result.err)
		case <-time.After(200 * time.Millisecond):
		}
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = child.Wait()
		select {
		case result := <-done:
			if result.err != nil {
				t.Fatalf("Recreate the adapter after owner termination: %v; owner: %s", result.err, &output)
			}
			if err := result.packets.Stop(); err != nil {
				t.Fatal(err)
			}
			assertPacketAdapterGone(t)
		case <-time.After(2 * adapterTimeout):
			t.Fatal("The replacement packet worker did not become ready")
		}
	})
	t.Run("unexpected HEV return", func(t *testing.T) {
		state := t.TempDir()
		packets, err := StartPackets(packetTestConfig(t, config, state), hevDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := packets.Stop(); err != nil {
				t.Errorf("Stop HEV: %v", err)
			}
		}()
		packets.mu.Lock()
		packets.quit.Call()
		packets.mu.Unlock()
		select {
		case err := <-packets.Done():
			if err == nil {
				t.Fatal("An unexpected HEV return did not report an error.")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Done did not report the HEV return.")
		}
		if err := packets.Stop(); err != nil {
			t.Fatal(err)
		}
		assertPacketAdapterGone(t)
	})
}

func packetTestConfig(t *testing.T, config, state string) string {
	t.Helper()
	logPath := filepath.Join(state, "hev.log")
	t.Cleanup(func() {
		if t.Failed() {
			data, err := os.ReadFile(logPath)
			t.Logf("HEV log: %s (read error: %v)", data, err)
		}
	})
	config = strings.Replace(config, "log-file: NUL", "log-file: "+filepath.ToSlash(logPath), 1)
	return strings.Replace(config, "log-level: error", "log-level: debug", 1)
}

func servePacketSOCKS(listener net.Listener) error {
	deadline := time.Now().Add(10 * time.Second)
	_ = listener.(*net.TCPListener).SetDeadline(deadline)
	for {
		conn, err := listener.Accept()
		if err != nil {
			return fmt.Errorf("Accept SOCKS: %w", err)
		}
		_ = conn.SetDeadline(deadline)
		handled, err := servePacketSOCKSConnection(conn)
		conn.Close()
		if err != nil || handled {
			return err
		}
	}
}

func servePacketSOCKSConnection(conn net.Conn) (bool, error) {
	var header [2]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return false, fmt.Errorf("Read SOCKS greeting: %w", err)
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return false, fmt.Errorf("Read SOCKS methods: %w", err)
	}
	if header[0] != 5 || !bytes.Contains(methods, []byte{0}) {
		return false, fmt.Errorf("Unsupported SOCKS greeting: %v %v", header, methods)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return false, fmt.Errorf("Write SOCKS method: %w", err)
	}
	var request [10]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return false, fmt.Errorf("Read SOCKS request: %w", err)
	}
	// Windows background traffic also asks HEV for UDP associations.
	if bytes.Equal(request[:], []byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}) {
		_, err := conn.Write([]byte{5, 7, 0, 1, 0, 0, 0, 0, 0, 0})
		return false, err
	}
	if !bytes.Equal(request[:4], []byte{5, 1, 0, 1}) || !net.IP(request[4:8]).Equal(net.ParseIP("172.19.0.2")) || binary.BigEndian.Uint16(request[8:]) != 18080 {
		return false, fmt.Errorf("Unexpected SOCKS destination: %v", request)
	}
	if _, err := conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		return false, fmt.Errorf("Write SOCKS response: %w", err)
	}
	payload := make([]byte, len("wayveil-packet-tunnel"))
	if _, err := io.ReadFull(conn, payload); err != nil {
		return false, fmt.Errorf("Read SOCKS payload: %w", err)
	}
	_, err := conn.Write(payload)
	return true, err
}

func powershell(t *testing.T, script string) {
	t.Helper()
	if output, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference = 'Stop'; "+script).CombinedOutput(); err != nil {
		t.Fatalf("Test route: %v: %s", err, output)
	}
}

func assertPacketAdapterGone(t *testing.T) {
	t.Helper()
	adapter, err := packetAdapter()
	if err != nil || adapter != nil {
		t.Fatalf("Adapter remains after HEV stopped: adapter=%v, error=%v", adapter, err)
	}
}
