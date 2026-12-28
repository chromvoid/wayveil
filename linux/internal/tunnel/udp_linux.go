//go:build linux && cgo

package tunnel

import (
	"bufio"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/apernet/hysteria/core/v2/client"
	"wayveil/linux/internal/engine"
)

type udpRoutes map[netip.Addr]netip.Addr

func loadUDPMap(path string) (udpRoutes, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	pool := netip.MustParsePrefix("198.18.0.0/15")
	routes := make(udpRoutes)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			return nil, errors.New("expected a FakeIP and target IPv4")
		}
		fake, _ := netip.ParseAddr(fields[0])
		target, _ := netip.ParseAddr(fields[1])
		if !pool.Contains(fake) || routes[fake].IsValid() || !target.Is4() || !target.IsGlobalUnicast() || target.IsPrivate() || pool.Contains(target) {
			return nil, errors.New("invalid or duplicate gateway UDP binding")
		}
		routes[fake] = target
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(routes) == 0 {
		return nil, errors.New("empty gateway UDP map")
	}
	return routes, nil
}

type udpTuple struct{ src, dst netip.AddrPort }

type udpFlow struct {
	conn   client.HyUDPConn
	target string
	last   time.Time
}

type udpWorker struct {
	tun         *os.File
	lookup      func(netip.Addr) (netip.Addr, bool)
	limit       int
	open        func() (client.HyUDPConn, error)
	done        chan error
	readStopped chan struct{}
	wg          sync.WaitGroup
	mu          sync.Mutex
	flows       map[udpTuple]*udpFlow
}

func startGatewayUDP(core engine.Engine, tun *os.File, lookup func(netip.Addr) (netip.Addr, bool), limit int) (packetWorker, error) {
	transport, ok := core.(interface {
		OpenGatewayUDP() (client.HyUDPConn, error)
	})
	if !ok || tun == nil {
		return nil, errors.New("missing gateway UDP transport or TUN")
	}
	// Restart retains the TUN. Interrupt this worker's I/O without closing it.
	if err := tun.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	w := &udpWorker{
		tun: tun, lookup: lookup, limit: limit, open: transport.OpenGatewayUDP,
		done: make(chan error, 1), readStopped: make(chan struct{}), flows: make(map[udpTuple]*udpFlow),
	}
	w.wg.Add(2)
	go w.read()
	go w.expire()
	return w, nil
}

func (w *udpWorker) Done() <-chan error      { return w.done }
func (w *udpWorker) Stats() (uint64, uint64) { return 0, 0 } // The core counts transport bytes.
func (w *udpWorker) Stop() error {
	if err := w.tun.SetDeadline(time.Now()); err != nil {
		return err
	}
	w.wg.Wait()
	return nil
}

func (w *udpWorker) read() {
	defer w.wg.Done()
	defer close(w.readStopped)
	buf := make([]byte, 65535)
	for {
		n, err := w.tun.Read(buf)
		if err != nil {
			w.done <- err
			return
		}
		key, body := parseUDP(buf[:n])
		if body == nil {
			continue
		}
		w.mu.Lock()
		flow := w.flows[key]
		if flow == nil && len(w.flows) < w.limit {
			w.mu.Unlock()
			target, ok := w.lookup(key.dst.Addr())
			if !ok {
				continue
			}
			// The TUN reader is the sole creator of flows. Never hold the
			// session lock across a lookup or opening a transport.
			conn, err := w.open()
			w.mu.Lock()
			if err == nil {
				flow = &udpFlow{conn: conn, target: netip.AddrPortFrom(target, key.dst.Port()).String()}
				w.flows[key] = flow
				w.wg.Add(1)
				go w.reply(key, flow)
			}
		}
		if flow != nil {
			flow.last = time.Now()
		}
		w.mu.Unlock()
		if flow != nil && flow.conn.Send(body, flow.target) != nil {
			w.drop(key, flow)
		}
	}
}

func (w *udpWorker) drop(key udpTuple, f *udpFlow) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.flows[key] == f {
		delete(w.flows, key)
		_ = f.conn.Close()
	}
}

func (w *udpWorker) expire() {
	defer w.wg.Done()
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		var cutoff time.Time
		select {
		case now := <-ticker.C:
			cutoff = now.Add(-time.Minute)
		case <-w.readStopped:
		}
		w.mu.Lock()
		for key, f := range w.flows {
			if cutoff.IsZero() || f.last.Before(cutoff) {
				delete(w.flows, key)
				_ = f.conn.Close()
			}
		}
		w.mu.Unlock()
		if cutoff.IsZero() {
			return
		}
	}
}

func (w *udpWorker) reply(key udpTuple, f *udpFlow) {
	defer w.wg.Done()
	defer w.drop(key, f)
	buf := make([]byte, 1500)
	for {
		data, peer, err := f.conn.Receive()
		if err != nil {
			return
		}
		if peer != f.target || len(data) > 65507 {
			continue
		}
		if len(data)+28 > len(buf) {
			buf = make([]byte, len(data)+28)
		}
		packet := udpReply(buf, key, data)
		w.mu.Lock()
		current := w.flows[key] == f
		if current {
			f.last = time.Now()
		}
		w.mu.Unlock()
		if !current {
			return
		}
		if _, err = w.tun.Write(packet); err != nil {
			return
		}
	}
}

// Only ordinary, complete IPv4 datagrams enter this TUN. Never treat a
// fragment, a truncated payload or an IP option as a new association.
func parseUDP(p []byte) (udpTuple, []byte) {
	u := binary.BigEndian.Uint16
	if len(p) <= 28 || p[0] != 0x45 || p[9] != 17 || p[8] == 0 || u(p[6:])&0xbfff != 0 ||
		int(u(p[2:])) != len(p) || int(u(p[24:])) != len(p)-20 || u(p[20:]) == 0 || u(p[22:]) == 0 ||
		checksum(p[:20], 0) != 0 || (u(p[26:]) != 0 && udpChecksum(p) != 0) {
		return udpTuple{}, nil
	}
	src := netip.AddrFrom4([4]byte(p[12:16]))
	dst := netip.AddrFrom4([4]byte(p[16:20]))
	if !src.IsGlobalUnicast() {
		return udpTuple{}, nil
	}
	return udpTuple{netip.AddrPortFrom(src, u(p[20:])), netip.AddrPortFrom(dst, u(p[22:]))}, p[28:]
}

func udpReply(buf []byte, key udpTuple, body []byte) []byte {
	p := buf[:28+len(body)]
	clear(p[:28])
	put := binary.BigEndian.PutUint16
	p[0], p[8], p[9] = 0x45, 64, 17
	put(p[2:], uint16(len(p)))
	copy(p[12:], key.dst.Addr().AsSlice())
	copy(p[16:], key.src.Addr().AsSlice())
	put(p[10:], checksum(p[:20], 0))
	put(p[20:], key.dst.Port())
	put(p[22:], key.src.Port())
	put(p[24:], uint16(len(p)-20))
	copy(p[28:], body)
	sum := udpChecksum(p)
	if sum == 0 {
		sum = 0xffff
	}
	put(p[26:], sum)
	return p
}

// The pseudo-header consists of the two addresses, protocol and UDP length.
func udpChecksum(p []byte) uint16 { return checksum(p[12:], 17+uint32(len(p)-20)) }

func checksum(p []byte, sum uint32) uint16 {
	for len(p) >= 2 {
		sum += uint32(binary.BigEndian.Uint16(p))
		p = p[2:]
	}
	if len(p) > 0 {
		sum += uint32(p[0]) << 8
	}
	for sum > 65535 {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}
