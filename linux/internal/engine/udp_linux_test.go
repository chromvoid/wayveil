//go:build linux && cgo

package engine

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestGatewayBatchAccounting(t *testing.T) {
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	var tx, rx atomic.Int64
	c := (policyPlatform{}).GatewayUDP(udp, udp, &tx, &rx).(*gatewayUDP)
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer := udp.LocalAddr().(*net.UDPAddr)
	for _, payload := range []string{"abc", "defgh"} {
		if _, _, err := c.WriteMsgUDP([]byte(payload), nil, peer); err != nil {
			t.Fatal(err)
		}
	}
	msgs := make([]ipv4.Message, 8)
	for i := range msgs {
		msgs[i].Buffers = [][]byte{make([]byte, 32)}
		msgs[i].OOB = make([]byte, 128)
		msgs[i].N = 32 // Unused entries can retain an earlier length.
	}
	n, err := c.ReadBatch(msgs, 0)
	if err != nil || n != 2 || msgs[0].N != 3 || msgs[1].N != 5 {
		t.Fatalf("batch got %d messages: %v", n, err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.WriteMsgUDP([]byte("closed"), nil, peer); err == nil {
		t.Fatal("sent after Close")
	}
	if tx.Load() != 8 || rx.Load() != 8 {
		t.Fatalf("unexpected accounting: tx=%d rx=%d", tx.Load(), rx.Load())
	}
}
