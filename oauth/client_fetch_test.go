package oauth

// Without the database: the addresses a client id metadata document is never
// fetched from (client.go). The fetch is made to a url the caller chooses, so
// every address that is not a public internet host is refused, in each form
// that reaches one: the address itself, ipv4-mapped, and the ipv6 prefixes
// that carry an ipv4 address (nat64, 6to4).

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

// Before, only loopback, private, link-local, multicast and unspecified
// addresses were refused, so a document could be fetched from the shared
// address space of carrier-grade nat (and the overlay networks that use it),
// "this network", the benchmarking range, the reserved range and the
// broadcast address, or through an ipv6 form that carries a private ipv4
// address.
func TestCimdFetchRefusesSpecialPurposeAddresses(t *testing.T) {
	for _, address := range []string{
		"100.64.0.1",
		"100.127.255.254",
		"0.1.2.3",
		"192.0.0.8",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"255.255.255.255",
		"::ffff:100.64.0.1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:169.254.169.254",
		"::127.0.0.1",
		"64:ff9b::a00:1",
		"64:ff9b::7f00:1",
		"64:ff9b:1::a00:1",
		"2002:a00:1::1",
		"2002:7f00:1::1",
		"2001:0:a00:1::1",
		"100::1",
		"fec0::1",
		"64:ff9b::a00:1%eth0",
		"fec0::1%1",
		// refused before as well
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.0.1",
		"169.254.169.254",
		"::1",
		"fd00::1",
		"fe80::1",
		"0.0.0.0",
		"::",
	} {
		addr := netip.MustParseAddr(address)
		if publicAddr(addr) {
			t.Errorf("%s is fetched from", address)
		}

		host := address
		if addr.Is6() {
			// a url escapes the zone's mark
			host = "[" + strings.ReplaceAll(address, "%", "%25") + "]"
		}
		documentUrl, err := url.Parse("https://" + host + "/client.json")
		if err != nil {
			t.Fatal(err)
		}
		if validateCimdUrl(documentUrl) == nil {
			t.Errorf("a client_id at %s is fetched", address)
		}
	}
}

// Public addresses are fetched from: the documentation ranges stand in for
// public hosts here.
func TestCimdFetchAllowsPublicAddresses(t *testing.T) {
	for _, address := range []string{
		"192.0.2.1",
		"198.51.100.1",
		"203.0.113.1",
		"2001:db8::1",
	} {
		if !publicAddr(netip.MustParseAddr(address)) {
			t.Errorf("%s is refused", address)
		}
	}
}
