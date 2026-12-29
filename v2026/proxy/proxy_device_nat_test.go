package proxy

// A WireGuard peer's address through the device's tunnel nat (threat model
// §9.4, proxy_device_tunnel_nat.go). A wg peer's tunnel address is allocated
// from a durable pool and written into its config, so it is stable across
// sessions and the same at every provider in the peer's window, which lets
// colluding providers tell that those flows belong to one client. The device
// maps the peer's address when the peer attaches; its multi client sends the
// peer's packets from the mapping's entry and restores the peer's address on
// each return (connect tunnel_nat.go, whose tests pin the rewrite). These
// tests pin the device's part: when it maps, how long a mapping holds, what a
// failed map does, and the return match. That the providers of a device
// NewProxyDevice builds read only entries is proxy_device_tunnel_nat_test.go's.

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// natTestChecksum is the standard one's-complement sum. Kept local so this
// package needs no packet library: the incremental-repair arithmetic is
// connect's contract and is tested there against full recomputation; the
// package's tests build packets with it and check them with a verify-to-zero
// sum that is independent of how any repair was computed.
func natTestChecksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for 0xffff < sum {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

func natPeerAddr(t *testing.T) netip.Addr {
	t.Helper()
	addr, err := netip.ParseAddr("10.55.12.34")
	if err != nil {
		t.Fatalf("parse: %s", err)
	}
	return addr
}

// buildWgTestPacket hand-builds a valid IPv4/TCP packet with both checksums
// computed, so the tests start from a packet a real stack would accept.
func buildWgTestPacket(t *testing.T, source string, destination string, payload string) []byte {
	t.Helper()
	src, err := netip.ParseAddr(source)
	if err != nil {
		t.Fatalf("parse %s: %s", source, err)
	}
	dst, err := netip.ParseAddr(destination)
	if err != nil {
		t.Fatalf("parse %s: %s", destination, err)
	}
	body := []byte(payload)
	const headerSize = 20
	const tcpSize = 20
	packet := make([]byte, headerSize+tcpSize+len(body))

	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	binary.BigEndian.PutUint16(packet[4:6], 0x1234)
	packet[8] = 64
	packet[9] = 6 // tcp
	s4, d4 := src.As4(), dst.As4()
	copy(packet[12:16], s4[:])
	copy(packet[16:20], d4[:])
	binary.BigEndian.PutUint16(packet[10:12], natTestChecksum(packet[0:headerSize]))

	tcp := packet[headerSize:]
	binary.BigEndian.PutUint16(tcp[0:2], 51423)
	binary.BigEndian.PutUint16(tcp[2:4], 443)
	binary.BigEndian.PutUint32(tcp[4:8], 0x1000)
	tcp[12] = 5 << 4
	tcp[13] = 0x18 // psh|ack
	binary.BigEndian.PutUint16(tcp[14:16], 502)
	copy(tcp[tcpSize:], body)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(packet))
	return packet
}

// tcpPseudoChecksum computes the TCP checksum over the pseudo-header plus the
// segment, with the checksum field already zero.
func tcpPseudoChecksum(packet []byte) uint16 {
	headerSize := int(packet[0]&0x0f) * 4
	tcp := packet[headerSize:]
	pseudo := make([]byte, 12+len(tcp))
	copy(pseudo[0:4], packet[12:16])
	copy(pseudo[4:8], packet[16:20])
	pseudo[9] = 6
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(tcp)))
	copy(pseudo[12:], tcp)
	binary.BigEndian.PutUint16(pseudo[12+16:12+18], 0)
	return natTestChecksum(pseudo)
}

func packetSource(packet []byte) netip.Addr {
	addr, _ := netip.AddrFromSlice(packet[12:16])
	return addr
}

func packetDestination(packet []byte) netip.Addr {
	addr, _ := netip.AddrFromSlice(packet[16:20])
	return addr
}

// wgTestDevice is a ProxyDevice with only the receive state the WireGuard
// paths touch. It has no DeviceLocal, so a peer's attachment maps nothing.
func wgTestDevice(t *testing.T) *ProxyDevice {
	t.Helper()
	return &ProxyDevice{receiveMonitor: connect.NewMonitor()}
}

// The peer's address is held when the peer attaches, before the sender that
// attached it sends, and stays held through a detach and a move until Close:
// a late packet from the peer still leaves from an entry. Close releases it
// for good, and a packet from it is dropped.
func TestProxyDeviceMapsAnAttachingPeerUntilClose(t *testing.T) {
	tunnelNat := connect.NewTunnelNat()
	peer := netip.MustParseAddr("192.0.2.40")
	movedPeer := netip.MustParseAddr("192.0.2.41")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	device := &ProxyDevice{
		ctx:                          ctx,
		cancel:                       cancel,
		receiveMonitor:               connect.NewMonitor(),
		mapTunnelNatAddressesForTest: tunnelNat.Map,
	}
	// held, and what leaves from it leaves from an entry
	leaves := func(source netip.Addr, when string) {
		t.Helper()
		if !tunnelNat.Holds(source) {
			t.Fatalf("%s: %s is not held", when, source)
		}
		if entry, ok := wgTestLeavesFrom(t, tunnelNat, source); !ok || !connect.IsTunnelNatAddress(entry) {
			t.Fatalf("%s: a packet from %s leaves from %s (sent %t), not an entry", when, source, entry, ok)
		}
	}
	receive := make(chan []byte, 1)
	device.SetReceiveForAddress(peer, receive)
	leaves(peer, "attached")
	device.SetReceiveForAddress(peer, nil)
	leaves(peer, "detached")
	device.SetReceiveForAddress(peer, receive)
	leaves(peer, "attached again")
	device.SetReceiveForAddress(movedPeer, receive)
	leaves(movedPeer, "moved")
	leaves(peer, "moved off")

	if err := device.Close(); err != nil {
		t.Fatal(err)
	}
	for _, address := range []netip.Addr{peer, movedPeer} {
		if tunnelNat.Holds(address) {
			t.Errorf("%s is still held after close", address)
		}
		if entry, ok := wgTestLeavesFrom(t, tunnelNat, address); ok {
			t.Errorf("a packet from %s left from %s after close", address, entry)
		}
	}
	// the holds are released for good
	device.SetReceiveForAddress(peer, make(chan []byte, 1))
	if tunnelNat.Holds(peer) {
		t.Errorf("an attach after close held %s", peer)
	}
}

// Runs the first packet of a connection from source through the tunnel nat,
// as the device's multi client does, and returns the source it leaves from,
// or false when the nat drops it.
func wgTestLeavesFrom(t *testing.T, tunnelNat *connect.TunnelNat, source netip.Addr) (netip.Addr, bool) {
	t.Helper()
	packet := buildWgTestPacket(t, source.String(), "203.0.113.84", "leaves")
	tcp := packet[20:]
	// a connection the nat has not seen opens with a syn
	tcp[13] = 0x02
	binary.BigEndian.PutUint16(tcp[16:18], 0)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(packet))
	if !tunnelNat.Egress(packet) {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte(packet[12:16])), true
}

// A peer address the tunnel nat refuses to hold, such as one of its own
// entries, cancels the device rather than letting the peer's packets leave
// with its own address.
func TestProxyDeviceCancelsWhenItsPeerCannotBeMapped(t *testing.T) {
	tunnelNat := connect.NewTunnelNat()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// an entry of the tunnel nat's list, which it never holds as a local
	// address
	peer := netip.MustParseAddr("10.0.0.5")
	sentPacketCount := 0
	device := &ProxyDevice{
		ctx:                          ctx,
		cancel:                       cancel,
		receiveMonitor:               connect.NewMonitor(),
		mapTunnelNatAddressesForTest: tunnelNat.Map,
		sendOwnedPacketForTest: func(packet []byte) bool {
			sentPacketCount += 1
			connect.MessagePoolReturn(packet)
			return true
		},
		sendOwnedPacketsForTest: func(packets [][]byte) int {
			sentPacketCount += len(packets)
			for _, packet := range packets {
				connect.MessagePoolReturn(packet)
			}
			return len(packets)
		},
	}
	device.SetReceiveForAddress(peer, make(chan []byte, 1))
	if tunnelNat.Holds(peer) {
		t.Fatal("the tunnel nat holds an address of its own list")
	}
	if ctx.Err() == nil {
		t.Error("the device runs on with its peer unmapped")
	}
	packet := buildWgTestPacket(t, peer.String(), "203.0.113.82", "unmapped")
	device.Send(packet)
	device.SendBorrowedBatch([][]byte{packet}, 0)
	if sentPacketCount != 0 {
		t.Fatalf("the device sent %d packets from its unmapped peer", sentPacketCount)
	}
}

// A return reaches the device restored to the peer's own address, so that is
// the address the device matches the peer's returns on; a return to an entry
// is not the peer's.
func TestProxyDeviceReturnIsMatchedOnThePeerAddress(t *testing.T) {
	peer := netip.MustParseAddr("192.0.2.43")
	device := wgTestDevice(t)
	device.SetReceiveForAddress(peer, make(chan []byte, 1))
	_, matchAddr, _ := device.receiveWithNotify()
	if matchAddr != peer {
		t.Fatalf("returns are matched on %s, want the peer's own %s", matchAddr, peer)
	}
	restored := buildWgTestPacket(t, "203.0.113.83", peer.String(), "restored")
	if !proxyPacketMatchesReceiveAddress(restored, matchAddr) {
		t.Fatal("a return to the peer's own address missed the peer")
	}
	for _, entry := range connect.TunnelNatAddresses() {
		if !entry.Is4() {
			continue
		}
		unrestored := buildWgTestPacket(t, "203.0.113.83", entry.String(), "unrestored")
		if proxyPacketMatchesReceiveAddress(unrestored, matchAddr) {
			t.Fatalf("a return to the entry %s matched the peer", entry)
		}
	}
}

// A correct checksum makes its covered region sum to zero, which checks the
// repair without reproducing how it was computed.
func assertWgChecksums(t *testing.T, packet []byte) {
	t.Helper()
	headerSize := int(packet[0]&0x0f) * 4
	if got := natTestChecksum(packet[0:headerSize]); got != 0 {
		t.Errorf("ipv4 header checksum does not verify (%#x)", got)
	}
	tcp := packet[headerSize:]
	pseudo := make([]byte, 12+len(tcp))
	copy(pseudo[0:4], packet[12:16])
	copy(pseudo[4:8], packet[16:20])
	pseudo[9] = 6
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(len(tcp)))
	copy(pseudo[12:], tcp)
	if got := natTestChecksum(pseudo); got != 0 {
		t.Errorf("tcp checksum does not verify (%#x)", got)
	}
}
