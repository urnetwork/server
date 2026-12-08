package proxy

// The tcp mss of a WireGuard peer's connections, clamped to the tunnel.
//
// The inner path is built for packets of the tunnel mtu: the device's
// ProxyDeviceSettings.Mtu, connect.DefaultTunnelMtu (1280), which the
// providers' packetizers use too. A peer's WireGuard client sizes its segments
// by its own interface mtu, which the config leaves at the client's default by
// naming none (1420 for wg-quick and the desktop apps; owner, 2026-12-07:
// "Keep the 1420 default + clamp"), and an exit sizes the segments it returns
// by the smaller of its packetizer's mtu and the peer's mss. An exit whose
// packetizer predates connect's 1280 (1440 before 2026-08-18) returns 1420
// byte packets to such a peer: WireGuard datagrams of 1480 bytes over ipv4
// and 1500 over ipv6, which any client path below 1500 bytes drops with
// nothing to tell the exit, so a TLS handshake stalls after its first flight.
// Clamping the mss of the handshake in both directions, as a tunnel router
// does, keeps every segment of the connection within one packet of the tunnel
// mtu whatever the peer's mtu and the exit's version.

import (
	"encoding/binary"

	"github.com/urnetwork/connect/v2026"
)

// The largest mss a WireGuard peer's tcp may announce or be announced: one
// inner ipv4 packet of the device's mtu. 0, for a device without settings,
// clamps nothing.
func (self *ProxyDevice) wireGuardMssCap() int {
	if self.settings == nil || self.settings.Mtu <= 0 {
		return 0
	}
	return self.settings.Mtu - connect.Ipv4HeaderSizeWithoutExtensions - connect.TcpHeaderSizeWithoutExtensions
}

// Lowers the mss option of an ipv4 tcp syn or syn-ack to maxMss in place, and
// repairs the tcp checksum incrementally (RFC 1624). Reports whether the
// packet changed. Every other packet, and a syn whose mss is already within
// maxMss or that has none, is left as it is. A non-positive maxMss clamps
// nothing. Allocation free: it runs on every WireGuard packet.
func clampTcpMss(packet []byte, maxMss int) bool {
	if maxMss <= 0 || len(packet) < connect.Ipv4HeaderSizeWithoutExtensions || packet[0]>>4 != 4 || packet[9] != 6 {
		return false
	}
	// only the first fragment carries the tcp header
	if binary.BigEndian.Uint16(packet[6:8])&0x1fff != 0 {
		return false
	}
	ipHeaderByteCount := int(packet[0]&0x0f) * 4
	if ipHeaderByteCount < connect.Ipv4HeaderSizeWithoutExtensions || len(packet) < ipHeaderByteCount+connect.TcpHeaderSizeWithoutExtensions {
		return false
	}
	tcp := packet[ipHeaderByteCount:]
	// syn, alone or with ack
	if tcp[13]&0x02 == 0 {
		return false
	}
	tcpHeaderByteCount := int(tcp[12]>>4) * 4
	if tcpHeaderByteCount < connect.TcpHeaderSizeWithoutExtensions || len(tcp) < tcpHeaderByteCount {
		return false
	}
	for i := connect.TcpHeaderSizeWithoutExtensions; i < tcpHeaderByteCount; {
		switch tcp[i] {
		case 0:
			// end of the option list
			return false
		case 1:
			// no-operation
			i += 1
			continue
		}
		if tcpHeaderByteCount <= i+1 {
			return false
		}
		optionByteCount := int(tcp[i+1])
		if optionByteCount < 2 || tcpHeaderByteCount < i+optionByteCount {
			return false
		}
		if tcp[i] == 2 && optionByteCount == 4 {
			if int(binary.BigEndian.Uint16(tcp[i+2:i+4])) <= maxMss {
				return false
			}
			// the checksum sums 16 bit words from the start of the tcp header,
			// so repair over the words the value spans: two at an odd offset.
			// An option's 4 bytes end before the header does, so the words fit.
			valueOffset := i + 2
			wordOffset := valueOffset &^ 1
			wordEnd := wordOffset + 2
			if valueOffset != wordOffset {
				wordEnd = wordOffset + 4
			}
			var oldWords [4]byte
			copy(oldWords[:], tcp[wordOffset:wordEnd])
			binary.BigEndian.PutUint16(tcp[valueOffset:valueOffset+2], uint16(maxMss))
			checksum := binary.BigEndian.Uint16(tcp[16:18])
			binary.BigEndian.PutUint16(tcp[16:18], tcpChecksumReplace(checksum, oldWords[:wordEnd-wordOffset], tcp[wordOffset:wordEnd]))
			return true
		}
		i += optionByteCount
	}
	return false
}

// Applies RFC 1624 eqn. 3, HC' = ~(~HC + ~m + m'), for 16 bit aligned words
// replaced from oldWords to newWords, of the same even length.
func tcpChecksumReplace(checksum uint16, oldWords []byte, newWords []byte) uint16 {
	sum := uint32(^checksum)
	for i := 0; i+1 < len(oldWords); i += 2 {
		sum += uint32(^binary.BigEndian.Uint16(oldWords[i:i+2])) & 0xffff
	}
	for i := 0; i+1 < len(newWords); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(newWords[i : i+2]))
	}
	for 0xffff < sum {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}
