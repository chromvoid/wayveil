//go:build linux && cgo

package engine

import (
	"net"
	"net/netip"
	"sync/atomic"
	"syscall"

	"golang.org/x/net/ipv4"
	"wayveil/linux/internal/fakeip"
)

// Only the policy gateway supplies the optional hook in the pinned app.
// Do not expose the raw socket for transports that transform each datagram.
type policyPlatform struct{ Platform }

func StartPolicy(config []byte, platform Platform) (Engine, error) {
	return Start(config, policyPlatform{platform})
}

type fakePlatform struct {
	policyPlatform
	dir string
}

func (p fakePlatform) GatewayFakeIP(ip netip.Addr) (netip.Addr, bool) {
	return fakeip.Lookup(p.dir, ip)
}

func StartFakeIP(config []byte, platform Platform, dir string) (Engine, error) {
	return Start(config, fakePlatform{policyPlatform{platform}, dir})
}

func (policyPlatform) GatewayUDP(udp *net.UDPConn, tracked net.PacketConn, tx, rx *atomic.Int64) net.PacketConn {
	return &gatewayUDP{PacketConn: tracked, udp: udp, batch: ipv4.NewPacketConn(udp), tx: tx, rx: rx}
}

// Keep Close, deadlines and ordinary packet I/O on the tracked connection.
// quic-go uses the extra methods for recvmmsg, ECN and optional UDP_SEGMENT.
// Count only completed I/O because it may retry a rejected GSO write.
type gatewayUDP struct {
	net.PacketConn
	udp   *net.UDPConn
	batch *ipv4.PacketConn
	tx    *atomic.Int64
	rx    *atomic.Int64
}

func (c *gatewayUDP) SyscallConn() (syscall.RawConn, error) { return c.udp.SyscallConn() }
func (c *gatewayUDP) SetReadBuffer(n int) error             { return c.udp.SetReadBuffer(n) }
func (c *gatewayUDP) SetWriteBuffer(n int) error            { return c.udp.SetWriteBuffer(n) }

func (c *gatewayUDP) ReadBatch(ms []ipv4.Message, flags int) (int, error) {
	n, err := c.batch.ReadBatch(ms, flags)
	var size int64
	for i := 0; i < n; i++ {
		size += int64(ms[i].N)
	}
	c.rx.Add(size)
	return n, err
}

func (c *gatewayUDP) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	n, nn, flags, addr, err := c.udp.ReadMsgUDP(b, oob)
	c.rx.Add(int64(n))
	return n, nn, flags, addr, err
}

func (c *gatewayUDP) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	n, nn, err := c.udp.WriteMsgUDP(b, oob, addr)
	c.tx.Add(int64(n))
	return n, nn, err
}
