package server

import (
	"net"
	"net/netip"
	"testing"
)

// The hosts of a site share its ipv6 allocation, not a /64, and a private or
// very wide interface network makes no public address the site's own.
func TestOwnNetworkIsTheSitesPublicAddresses(t *testing.T) {
	interfaceAddrs := []net.Addr{}
	for _, cidr := range []string{
		"127.0.0.1/8", "::1/128", "192.168.51.7/24", "fd00:1234::1/64", "fe80::1/64",
		"2001:db8:77:1::7/64", "2001:db8:88:1::7/128",
		"203.0.113.9/28", "198.51.100.9/8",
	} {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		interfaceAddrs = append(interfaceAddrs, &net.IPNet{IP: ip, Mask: ipNet.Mask})
	}
	for address, want := range map[string]bool{
		"2001:db8:77:1::7":    true,
		"2001:db8:77:1::43":   true,
		"2001:db8:77:ff::43":  true,
		"2001:db8:88:9::43":   true,
		"2001:db8:78:1::43":   false,
		"203.0.113.9":         true,
		"203.0.113.14":        true,
		"::ffff:203.0.113.14": true,
		"203.0.113.99":        false,
		"198.51.100.9":        true,
		"198.51.100.10":       false,
	} {
		if got := ownNetworkContains(interfaceAddrs, netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: own network %t, want %t", address, got, want)
		}
	}
	if ownNetworkContains(nil, netip.MustParseAddr("2001:db8:77:1::7")) {
		t.Error("a host without interfaces has an own network")
	}
	if _, err := IsOwnNetworkAddr(netip.MustParseAddr("2001:db8::1")); err != nil {
		t.Errorf("this host's interfaces: %v", err)
	}
}
