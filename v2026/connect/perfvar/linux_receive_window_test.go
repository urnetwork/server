package perfvar

import (
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"

	clientconnect "github.com/urnetwork/connect/v2026"
)

// Makes the application's host one that receives as Linux does. Its connections
// first take 64 KiB at a time and open further as bytes arrive, which decides
// how fast a download starts and how much of it can wait on the way. The TUN's
// own stack announces half of its receive buffer from the first acknowledgement
// on. So the stack gets a buffer that never limits, and its packets leave with
// the window that a Linux host announced after as many bytes.
type linuxReceiveWindow struct {
	connections map[linuxReceiveWindowConnection]*linuxReceiveWindowState
}

// addresses and ports, as they stand in the packet
type linuxReceiveWindowConnection [12]byte

type linuxReceiveWindowState struct {
	scale int
	// what the first acknowledgement after the SYN named: the first byte's number
	acknowledged bool
	firstNumber  uint32
}

const linuxReceiveWindowMaxByteCount = 6 * 1024 * 1024

// Measured on a Linux host, in KiB: what had arrived, and the window announced
// then. A straight line between two of them, and past the last one a byte more
// for each byte.
var linuxReceiveWindows = [][2]int{{0, 64}, {62, 74}, {136, 216}, {352, 648}, {1000, 1295}}

func linuxReceiveWindowByteCount(receivedByteCount int) int {
	last := linuxReceiveWindows[0]
	for _, next := range linuxReceiveWindows[1:] {
		if receivedByteCount < next[0]*1024 {
			return last[1]*1024 + (receivedByteCount-last[0]*1024)*(next[1]-last[1])/(next[0]-last[0])
		}
		last = next
	}
	return min(linuxReceiveWindowMaxByteCount, last[1]*1024+receivedByteCount-last[0]*1024)
}

// The receive buffer for the application's stack: it announces half of it.
func linuxReceiveWindowBuffer() clientconnect.TcpBufferRange {
	return clientconnect.TcpBufferRange{Min: 4 * 1024, Default: 2 * linuxReceiveWindowMaxByteCount, Max: 2 * linuxReceiveWindowMaxByteCount}
}

func newLinuxReceiveWindow() *linuxReceiveWindow {
	return &linuxReceiveWindow{connections: map[linuxReceiveWindowConnection]*linuxReceiveWindowState{}}
}

// Lowers the window in a packet that leaves the application's stack, one packet
// after the other. The packets of the handshake keep the stack's own window,
// which is less than Linux's, 28 KiB at most. The client's first bytes right
// after it name the 64 KiB. The pages' site has only an IPv4 address.
func (self *linuxReceiveWindow) apply(packet []byte) {
	ip := header.IPv4(packet)
	if len(packet) < header.IPv4MinimumSize || header.IPVersion(packet) != header.IPv4Version || ip.TransportProtocol() != header.TCPProtocolNumber ||
		len(packet) < int(ip.HeaderLength())+header.TCPMinimumSize {
		return
	}
	tcp := header.TCP(packet[ip.HeaderLength():])
	var connection linuxReceiveWindowConnection
	copy(connection[:8], packet[12:20])
	copy(connection[8:], tcp[:4])
	if tcp.Flags()&header.TCPFlagSyn != 0 {
		self.connections[connection] = &linuxReceiveWindowState{scale: header.ParseSynOptions(tcp.Options(), false).WS}
		return
	}
	state := self.connections[connection]
	if state == nil || tcp.Flags()&header.TCPFlagAck == 0 {
		return
	}
	if !state.acknowledged {
		state.acknowledged, state.firstNumber = true, tcp.AckNumber()
	}
	window := linuxReceiveWindowByteCount(int(tcp.AckNumber()-state.firstNumber)) >> max(0, state.scale)
	if last := tcp.WindowSize(); window < int(last) {
		tcp.SetWindowSize(uint16(window))
		// the checksum holds the complement of the sum
		tcp.SetChecksum(^checksum.Combine(^tcp.Checksum(), checksum.Combine(uint16(window), ^last)))
	}
}
