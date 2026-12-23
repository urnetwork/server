package dnswatch

import (
	"net/netip"
)

// Cloudflare's published address ranges (https://www.cloudflare.com/ips-v4
// and ips-v6, read 2026-12-09). A proxied name answers addresses of Cloudflare's
// edge, which are inside these ranges; a proxied name that answers an address
// outside them is no longer proxied, or no longer Cloudflare's. The ranges are
// a fact Cloudflare publishes, not a tunable: a change there is a change here.
var cloudflarePrefixes = mustParsePrefixes(
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
	"2400:cb00::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2405:b500::/32",
	"2405:8100::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
)

func mustParsePrefixes(prefixes ...string) []netip.Prefix {
	parsed := make([]netip.Prefix, 0, len(prefixes))
	for _, prefix := range prefixes {
		parsed = append(parsed, netip.MustParsePrefix(prefix))
	}
	return parsed
}

// Whether address is inside one of Cloudflare's published ranges.
func IsCloudflareAddress(address netip.Addr) bool {
	address = address.Unmap()
	for _, prefix := range cloudflarePrefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}
