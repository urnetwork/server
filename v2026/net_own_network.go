package server

import (
	"net"
	"net/netip"
)

// The width of the prefix around each of this host's public ipv6 addresses
// that is the site's own: a site's allocation, so the other hosts beside this
// one are in it whatever /64 each interface is on.
const ownNetworkIpv6PrefixBits = 48

// The shortest public ipv4 interface prefix that is the site's own whole; of
// a wider one, a shared segment or a bogus mask, only the address itself is.
const ownNetworkIpv4PrefixMinBits = 24

// Reports whether addr is a public address of this host or of its site. The
// hosts beside this one have global ipv6 addresses, so a rule that a target
// must be public lets a fetch whose url a caller chose reach what they serve
// to each other. The interfaces are read on each call; an error means that
// nothing is known, and a caller refuses the address.
func IsOwnNetworkAddr(addr netip.Addr) (bool, error) {
	interfaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return false, err
	}
	return ownNetworkContains(interfaceAddrs, addr), nil
}

func ownNetworkContains(interfaceAddrs []net.Addr, addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, interfaceAddr := range interfaceAddrs {
		ipNet, ok := interfaceAddr.(*net.IPNet)
		if !ok {
			continue
		}
		own, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		own = own.Unmap()
		// a private link is refused by its address alone, and its mask says
		// nothing about public space
		if !own.IsGlobalUnicast() || own.IsPrivate() {
			continue
		}
		bits := ownNetworkIpv6PrefixBits
		if own.Is4() {
			bits, _ = ipNet.Mask.Size()
			if bits < ownNetworkIpv4PrefixMinBits || own.BitLen() < bits {
				bits = own.BitLen()
			}
		}
		if prefix, err := own.Prefix(bits); err == nil && prefix.Contains(addr) {
			return true
		}
	}
	return false
}
