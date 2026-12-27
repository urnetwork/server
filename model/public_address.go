package model

// Which addresses api dials for a caller: a client id metadata document's host (server/oauth/client.go), a team's IdP
// (network_idp_model.go) and its audit webhooks (network_audit_webhook_model.go) are each a url somebody outside
// chooses, so a connection to one is made only to a public internet host, judged at the address it is made to.

import (
	"net/netip"
)

// Whether address is a public internet host. An ipv4-mapped address is judged
// as the ipv4 address it carries.
func PublicInternetAddress(address netip.Addr) bool {
	address = address.Unmap()
	// a zone names an interface of this host, so no public host has one, and
	// a prefix contains no address that has one
	if address.Zone() != "" {
		return false
	}
	// global unicast leaves out loopback, link-local, multicast, unspecified
	// and the ipv4 broadcast address
	if !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

// Global unicast ranges that are not public internet hosts (the iana
// special-purpose registries), or that carry an ipv4 address a host
// translates or tunnels to. The documentation ranges are left out: nothing is
// reached at one.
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
