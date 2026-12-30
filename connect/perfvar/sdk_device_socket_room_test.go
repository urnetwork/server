package perfvar

import (
	"net/netip"
	"sync"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// What the connections of the device's process, or of the platform, have sent. The
// emulated stack does not say what it still holds unsent, but every packet of theirs
// passes the network, so their numbers say what has left. Until it has, the next waits
// in the system's socket (carrySdkDeviceDial).
type sdkDeviceSockets struct {
	stateLock   sync.Mutex
	connections map[sdkDeviceSocketAddresses]*sdkDeviceSocketSent
}

type sdkDeviceSocketAddresses struct {
	local  netip.AddrPort
	remote netip.AddrPort
}

type sdkDeviceSocketSent struct {
	// of the connection's first byte, and of the first that has not left
	firstNumber uint32
	nextNumber  atomic.Uint32
	// has a value once more has left. No timer looks for it: one that is due
	// late leaves a fast line idle.
	more chan struct{}
}

func newSdkDeviceSockets() *sdkDeviceSockets {
	return &sdkDeviceSockets{connections: map[sdkDeviceSocketAddresses]*sdkDeviceSocketSent{}}
}

// Notes one packet that leaves the host, one after the other, from the SYN on.
func (self *sdkDeviceSockets) packetLeft(packet []byte) {
	ip := header.IPv4(packet)
	if len(packet) < header.IPv4MinimumSize || header.IPVersion(packet) != header.IPv4Version || ip.TransportProtocol() != header.TCPProtocolNumber ||
		len(packet) < int(ip.HeaderLength())+header.TCPMinimumSize {
		return
	}
	tcp := header.TCP(packet[ip.HeaderLength():])
	addresses := sdkDeviceSocketAddresses{
		local:  netip.AddrPortFrom(netip.AddrFrom4([4]byte(packet[12:16])), tcp.SourcePort()),
		remote: netip.AddrPortFrom(netip.AddrFrom4([4]byte(packet[16:20])), tcp.DestinationPort()),
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if tcp.Flags()&header.TCPFlagSyn != 0 {
		firstNumber := tcp.SequenceNumber() + 1
		if sent := self.connections[addresses]; sent != nil && sent.firstNumber == firstNumber {
			// sent again
			return
		}
		sent := &sdkDeviceSocketSent{firstNumber: firstNumber, more: make(chan struct{}, 1)}
		sent.nextNumber.Store(sent.firstNumber)
		self.connections[addresses] = sent
		return
	}
	sent := self.connections[addresses]
	if sent == nil {
		return
	}
	// a packet sent again is not news
	nextNumber := tcp.SequenceNumber() + uint32(len(tcp)-int(tcp.DataOffset()))
	if 0 < int32(nextNumber-sent.nextNumber.Load()) {
		sent.nextNumber.Store(nextNumber)
		select {
		case sent.more <- struct{}{}:
		default:
		}
	}
}

// The connection between the addresses, or nil when none has begun.
func (self *sdkDeviceSockets) sent(localAddress string, remoteAddress string) *sdkDeviceSocketSent {
	local, localErr := netip.ParseAddrPort(localAddress)
	remote, remoteErr := netip.ParseAddrPort(remoteAddress)
	if localErr != nil || remoteErr != nil {
		return nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.connections[sdkDeviceSocketAddresses{local: local, remote: remote}]
}
