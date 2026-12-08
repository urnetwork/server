package proxy

// A WireGuard peer's tcp through the tunnel, from a client left at its default
// interface mtu to an exit whose packetizer is larger than the tunnel's
// (wg_mss_clamp.go).

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/userwireguard/v2026/tun/tuntest"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// The mss option of an ipv4 tcp packet, or 0 for none.
func wgMssTestMss(packet []byte) int {
	tcp := packet[int(packet[0]&0x0f)*4:]
	tcpHeaderByteCount := int(tcp[12]>>4) * 4
	for i := 20; i < tcpHeaderByteCount; {
		switch tcp[i] {
		case 0:
			return 0
		case 1:
			i += 1
			continue
		}
		if tcp[i] == 2 {
			return int(binary.BigEndian.Uint16(tcp[i+2 : i+4]))
		}
		i += int(tcp[i+1])
	}
	return 0
}

// Whether an ipv4 tcp packet's tcp checksum is right.
func wgMssTestChecksumValid(packet []byte) bool {
	tcp := packet[int(packet[0]&0x0f)*4:]
	return binary.BigEndian.Uint16(tcp[16:18]) == tcpPseudoChecksum(packet)
}

// An ipv4 tcp packet with the given flags and options, valid checksums.
func wgMssTestPacket(source string, destination string, flags byte, options []byte, payload []byte) []byte {
	sourceAddr := netip.MustParseAddr(source).As4()
	destinationAddr := netip.MustParseAddr(destination).As4()
	tcpHeaderByteCount := 20 + len(options)
	packet := make([]byte, 20+tcpHeaderByteCount+len(payload))
	packet[0] = 0x45
	binary.BigEndian.PutUint16(packet[2:4], uint16(len(packet)))
	packet[8] = 64
	packet[9] = 6
	copy(packet[12:16], sourceAddr[:])
	copy(packet[16:20], destinationAddr[:])
	binary.BigEndian.PutUint16(packet[10:12], natTestChecksum(packet[:20]))
	tcp := packet[20:]
	binary.BigEndian.PutUint16(tcp[0:2], 40000)
	binary.BigEndian.PutUint16(tcp[2:4], 443)
	binary.BigEndian.PutUint32(tcp[4:8], 0x01020304)
	tcp[12] = byte(tcpHeaderByteCount/4) << 4
	tcp[13] = flags
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
	copy(tcp[20:], options)
	copy(tcp[tcpHeaderByteCount:], payload)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(packet))
	return packet
}

// The exit's syn-ack to a syn the exit received, announcing the exit's mss.
func wgMssTestSynAck(syn []byte, mss int) []byte {
	synTcp := syn[int(syn[0]&0x0f)*4:]
	options := []byte{2, 4, byte(mss >> 8), byte(mss)}
	synAck := wgMssTestPacket("192.0.2.80", "192.0.2.1", 0x12, options, nil)
	copy(synAck[12:16], syn[16:20])
	copy(synAck[16:20], syn[12:16])
	binary.BigEndian.PutUint16(synAck[10:12], 0)
	binary.BigEndian.PutUint16(synAck[10:12], natTestChecksum(synAck[:20]))
	tcp := synAck[20:]
	copy(tcp[0:2], synTcp[2:4])
	copy(tcp[2:4], synTcp[0:2])
	binary.BigEndian.PutUint32(tcp[4:8], 0x7f000000)
	binary.BigEndian.PutUint32(tcp[8:12], binary.BigEndian.Uint32(synTcp[4:8])+1)
	binary.BigEndian.PutUint16(tcp[16:18], tcpPseudoChecksum(synAck))
	return synAck
}

// A client at the WireGuard default mtu (1420) announces mss 1380, and an exit
// whose packetizer predates connect's 1280 announces 1400. Through the device
// the exit sees the tunnel's mss, and the client sees it too, so the client
// sends no packet larger than the tunnel mtu, and the exit returns none: before
// the clamp the exit saw 1380, and the client sent 1420 byte packets.
func TestWireGuardPeerTcpStaysWithinTheTunnelMtu(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peer := netip.MustParseAddr("10.55.12.35")
	tunDevice := tuntest.NewChannelTUN()
	client, err := newWgClientStack(ctx, peer, 1420, tunDevice)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseAndWait()

	device := natTestDevice(t, true, peer)
	device.ctx = ctx
	device.settings = DefaultProxyDeviceSettings()
	tunnelMtu := device.settings.Mtu
	if tunnelMtu != connect.DefaultTunnelMtu {
		t.Fatalf("the device mtu is %d, want the tunnel's %d", tunnelMtu, connect.DefaultTunnelMtu)
	}
	receive := make(chan []byte, 4)
	device.SetReceiveForAddress(peer, receive)
	providerPackets := make(chan []byte, 64)
	device.sendOwnedPacketForTest = func(packet []byte) bool {
		providerPackets <- bytes.Clone(packet)
		if !connect.MessagePoolReturn(packet) {
			t.Error("egress packet did not transfer its single pool owner")
		}
		return true
	}

	remote := tcpip.FullAddress{NIC: client.nicId, Addr: tcpip.AddrFrom4([4]byte{192, 0, 2, 80}), Port: 443}
	type dialResult struct {
		conn *gonet.TCPConn
		err  error
	}
	dialed := make(chan dialResult, 1)
	go func() {
		conn, err := gonet.DialContextTCP(ctx, client.stack, remote, ipv4.ProtocolNumber)
		dialed <- dialResult{conn: conn, err: err}
	}()
	outbound := func() []byte {
		t.Helper()
		select {
		case packet := <-tunDevice.Outbound:
			return packet
		case <-time.After(10 * time.Second):
			t.Fatal("the client sent nothing")
			return nil
		}
	}

	syn := outbound()
	if mss := wgMssTestMss(syn); mss != 1380 {
		t.Fatalf("the client's syn announces mss %d, want the 1420 mtu default 1380", mss)
	}
	if !device.Send(syn) {
		t.Fatal("the syn was not sent")
	}
	providerSyn := <-providerPackets
	maxMss := tunnelMtu - 40
	if mss := wgMssTestMss(providerSyn); mss != maxMss {
		t.Fatalf("the exit sees mss %d, want the tunnel's %d", mss, maxMss)
	}
	if !wgMssTestChecksumValid(providerSyn) {
		t.Fatal("the clamped syn's tcp checksum is wrong")
	}

	// an exit with the pre-1280 packetizer (1440) answers
	synAck := connect.MessagePoolCopy(wgMssTestSynAck(providerSyn, 1400))
	device.deliverReturnPackets([][]byte{synAck})
	var returned []byte
	select {
	case shared := <-receive:
		returned = bytes.Clone(shared)
		connect.MessagePoolReturn(shared)
	default:
		t.Fatal("the syn-ack did not reach the peer")
	}
	connect.MessagePoolReturn(synAck)
	if mss := wgMssTestMss(returned); mss != maxMss {
		t.Fatalf("the client sees mss %d, want the tunnel's %d", mss, maxMss)
	}
	if !wgMssTestChecksumValid(returned) || natTestChecksum(returned[:20]) != 0 {
		t.Fatal("the clamped syn-ack's checksums are wrong")
	}
	inbound := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(returned)})
	client.endpoint.InjectInbound(header.IPv4ProtocolNumber, inbound)
	inbound.DecRef()

	result := <-dialed
	if result.err != nil {
		t.Fatalf("the connection did not open: %v", result.err)
	}
	conn := result.conn
	defer conn.Close()
	const byteCount = 8 * 1024
	go func() {
		_, _ = io.Copy(conn, bytes.NewReader(make([]byte, byteCount)))
	}()
	sent := 0
	for sent < byteCount {
		packet := outbound()
		if len(packet) > tunnelMtu {
			t.Fatalf("the client sent a %d byte packet, over the tunnel mtu %d", len(packet), tunnelMtu)
		}
		tcp := packet[int(packet[0]&0x0f)*4:]
		sent += len(tcp) - int(tcp[12]>>4)*4
	}
}
