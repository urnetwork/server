// The addresses a hosted device shows the providers of its window.
//
// A WireGuard peer's tunnel address is allocated from a durable pool and
// written into its config, so it is stable across sessions and the same at
// every provider in the peer's window, which lets colluding providers tell
// that those flows belong to one client (threat model §9.4). The hosted tun's
// pooled address, which the HTTP and SOCKS flows leave from, would tell them
// the same of those flows.
//
// The device's tunnel nat (sdk DeviceLocal.MapTunnelNatAddresses, connect
// tunnel_nat.go) takes both off the wire. Its multi client sends each
// connection from a mapped address from an address of connect's reserved list
// and a port drawn for that connection, restores the address and port, ICMP
// quotes included, on each return, and drops a packet from an address no
// mapping holds. A mapped address therefore needs no rewrite here, and a
// return reaches the device already addressed to the tun or the peer.
// NewProxyDevice maps the tun's addresses and SetReceiveForAddress a peer's,
// each before its first packet. Close releases both after the device join.
//
// A peer address the nat refuses to map, an invalid one or one of its
// reserved list, cancels the device, whose packets from it would only be
// dropped; the WireGuard proxy builds a fresh device for the peer's next
// packet.
package proxy

import (
	"net/netip"

	"github.com/urnetwork/glog/v2026"
)

// Maps a peer's address unless an earlier attachment mapped it. The mapping
// holds until Close, so a packet the peer sends after a detach, or from an
// address the device moved off, still leaves through the nat. A canceled device
// maps nothing: Close may have released the mappings, and the device sends
// nothing. Callers hold stateLock.
func (self *ProxyDevice) mapPeerTunnelNatAddressWithLock(peerAddr netip.Addr) {
	if _, ok := self.peerTunnelNatUnmaps[peerAddr]; ok {
		return
	}
	if self.ctx != nil && self.ctx.Err() != nil {
		return
	}
	mapTunnelNatAddresses := self.mapTunnelNatAddressesForTest
	if mapTunnelNatAddresses == nil {
		if self.deviceLocal == nil {
			return
		}
		mapTunnelNatAddresses = self.deviceLocal.MapTunnelNatAddresses
	}
	unmap, err := mapTunnelNatAddresses([]netip.Addr{peerAddr})
	if err != nil {
		glog.Infof("[pd]the tunnel nat cannot map the wireguard peer; canceling the device: %s\n", err)
		if self.cancel != nil {
			self.cancel()
		}
		return
	}
	if self.peerTunnelNatUnmaps == nil {
		self.peerTunnelNatUnmaps = map[netip.Addr]func(){}
	}
	self.peerTunnelNatUnmaps[peerAddr] = unmap
}

// Releases the tun's mapping and every peer address's. Close calls it once,
// after the device join, when nothing of the device can send from a mapped
// address or receive a return to one.
func (self *ProxyDevice) unmapTunnelNatAddresses() {
	self.stateLock.Lock()
	peerTunnelNatUnmaps := self.peerTunnelNatUnmaps
	self.peerTunnelNatUnmaps = nil
	self.stateLock.Unlock()
	for _, unmap := range peerTunnelNatUnmaps {
		unmap()
	}
	if self.tunTunnelNatUnmap != nil {
		self.tunTunnelNatUnmap()
	}
}
