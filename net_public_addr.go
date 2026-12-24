package server

import (
	"net/netip"
)

// Reports whether addr is a public internet host. An ipv4-mapped address is
// judged as the ipv4 address it carries. The documentation ranges count as
// public (IsDocumentationAddr): nothing is reached at one.
func IsPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	// global unicast leaves out loopback, link-local, multicast, unspecified
	// and the ipv4 broadcast address
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
		return false
	}
	return !addrPrefixesContain(nonPublicPrefixes, addr)
}

// Reports whether addr is in a range reserved for documentation, which no host
// has.
func IsDocumentationAddr(addr netip.Addr) bool {
	return addrPrefixesContain(documentationPrefixes, addr.Unmap())
}

func addrPrefixesContain(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// Global unicast ranges that are not public internet hosts (the iana
// special-purpose registries), or that carry an ipv4 address a host
// translates or tunnels to.
var nonPublicPrefixes = []netip.Prefix{
	// "this network"
	netip.MustParsePrefix("0.0.0.0/8"),
	// shared address space: carrier-grade nat, and the overlay networks that
	// number hosts from it
	netip.MustParsePrefix("100.64.0.0/10"),
	// ietf protocol assignments
	netip.MustParsePrefix("192.0.0.0/24"),
	// benchmarking
	netip.MustParsePrefix("198.18.0.0/15"),
	// reserved
	netip.MustParsePrefix("240.0.0.0/4"),
	// ipv4-compatible (deprecated): carries an ipv4 address
	netip.MustParsePrefix("::/96"),
	// nat64, well-known and local-use: carries an ipv4 address
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	// discard-only
	netip.MustParsePrefix("100::/64"),
	// ietf protocol assignments, teredo among them
	netip.MustParsePrefix("2001::/23"),
	// 6to4: carries an ipv4 address
	netip.MustParsePrefix("2002::/16"),
	// site-local (deprecated)
	netip.MustParsePrefix("fec0::/10"),
}

var documentationPrefixes = []netip.Prefix{
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
}
