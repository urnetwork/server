// Verifies that teardown releases the device's tunnel nat mappings only once
// nothing of the device can still send from or return to a mapped address.
package proxy

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The tun's and the peer's mappings hold while a callback can still complete
// its return path, and are released after the device join.
func TestProxyDeviceCloseRetainsTunnelNatUntilDeviceJoin(t *testing.T) {
	tunnelNat := connect.NewTunnelNat()
	tunAddr := netip.MustParseAddr("192.0.2.54")
	peerAddr := netip.MustParseAddr("192.0.2.55")
	unmapTun, err := tunnelNat.Map([]netip.Addr{tunAddr})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	joinEntered := make(chan struct{})
	release := make(chan struct{})
	device := &ProxyDevice{
		ctx:                          ctx,
		cancel:                       cancel,
		receiveMonitor:               connect.NewMonitor(),
		tunTunnelNatUnmap:            unmapTun,
		mapTunnelNatAddressesForTest: tunnelNat.Map,
		closeDeviceLocalForTest: func() {
			close(joinEntered)
			<-release
		},
	}
	device.SetReceiveForAddress(peerAddr, make(chan []byte, 1))
	closed := make(chan error, 1)
	go func() { closed <- device.Close() }()
	<-joinEntered
	released := false
	defer func() {
		if !released {
			close(release)
			<-closed
		}
	}()
	if ctx.Err() == nil {
		t.Error("device join began before cancellation stopped new traffic")
	}
	latePacket := []byte("late-packet")
	if device.Send(latePacket) {
		t.Error("canceled device accepted a new packet")
	}
	if n := device.SendBorrowedBatch([][]byte{latePacket}, 0); n != 0 {
		t.Errorf("canceled device accepted %d new batch packets", n)
	}
	// The nil Tun makes any late return-path admission observable immediately.
	device.deliverReturnPackets([][]byte{latePacket})
	if !device.stateLock.TryLock() {
		t.Fatal("device join holds the receive state lock")
	}
	device.stateLock.Unlock()
	for _, address := range []netip.Addr{tunAddr, peerAddr} {
		if !tunnelNat.Holds(address) {
			t.Errorf("%s was released before the device join", address)
		}
	}

	released = true
	close(release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	for _, address := range []netip.Addr{tunAddr, peerAddr} {
		if tunnelNat.Holds(address) {
			t.Errorf("%s is still held after close", address)
		}
	}
}

// Concurrent and repeated callers share one join and one release of each
// mapping.
func TestProxyDeviceCloseJoinsAndUnmapsOnce(t *testing.T) {
	var joins atomic.Int32
	var tunUnmaps atomic.Int32
	var peerUnmaps atomic.Int32
	device := &ProxyDevice{
		tunTunnelNatUnmap: func() {
			tunUnmaps.Add(1)
		},
		peerTunnelNatUnmaps: map[netip.Addr]func(){
			netip.MustParseAddr("192.0.2.55"): func() {
				peerUnmaps.Add(1)
			},
		},
		closeDeviceLocalForTest: func() {
			joins.Add(1)
		},
	}
	start := make(chan struct{})
	closed := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			closed <- device.Close()
		}()
	}
	close(start)
	for range 2 {
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	}
	if err := device.Close(); err != nil {
		t.Fatal(err)
	}
	if got := joins.Load(); got != 1 {
		t.Fatalf("device workers joined %d times, want once", got)
	}
	if tunCount, peerCount := tunUnmaps.Load(), peerUnmaps.Load(); tunCount != 1 || peerCount != 1 {
		t.Fatalf("the tun was unmapped %d times and the peer %d times, want once each", tunCount, peerCount)
	}
}

// The cancellation barrier leaves an attach and the teardown unordered until
// Close joins. A race build catches an unguarded access to the mappings
// whichever side runs first, and an attach once the device is canceled leaves
// nothing mapped for Close to have missed.
func TestProxyDeviceCloseSynchronizesTunnelNatMappings(t *testing.T) {
	tunnelNat := connect.NewTunnelNat()
	peerAddr := netip.MustParseAddr("192.0.2.55")
	ctx, cancelCtx := context.WithCancel(t.Context())
	defer cancelCtx()
	cancelEntered := make(chan struct{})
	release := make(chan struct{})
	device := &ProxyDevice{
		ctx:                          ctx,
		receiveMonitor:               connect.NewMonitor(),
		mapTunnelNatAddressesForTest: tunnelNat.Map,
		cancel: func() {
			cancelCtx()
			close(cancelEntered)
			<-release
		},
	}
	closed := make(chan error, 1)
	go func() { closed <- device.Close() }()
	<-cancelEntered
	close(release)
	device.SetReceiveForAddress(peerAddr, make(chan []byte, 1))
	_, matchAddr, _ := device.receiveWithNotify()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if matchAddr != peerAddr {
		t.Fatalf("return routing changed during teardown: match = %v, want %v", matchAddr, peerAddr)
	}
	if tunnelNat.Holds(peerAddr) {
		t.Fatal("the peer is still held after close")
	}
}
