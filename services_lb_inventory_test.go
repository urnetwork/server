package server

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// A synthetic services.yml in the vault's shape: the active version's lb
// interfaces with yaml anchors and fields the inventory does not read, a
// transparent host, an address-less interface, a historical version and the
// optional move weights.
const servicesLbInventoryTestYaml = `
domain: synthetic.example
rate_limit: &default_rate_limit
    requests_per_second: 10
versions:
-   lb:
        ports:
            - 443
        interfaces:
            alpha-edge-0.synthetic.example:
                eno2:
                    docker_network: warpeno2
                    rate_limit: *default_rate_limit
                    dns_weight: 10
                    ipv4: 192.0.2.10
                    ipv6: "2001:db8::10"
                eno1:
                    dns_weight: 150
                    ipv4: 192.0.2.11
                eno3:
                    docker_network: warpeno3
            alpha-edge-1.synthetic.example:
                eno1np0:
                    ipv6: "2001:db8::21"
                    router: router-0
            relay.synthetic.example:
                eno1np0:
                    transparent: true
                    ipv4: 198.51.100.5
        move_weights:
            alpha-edge-1.synthetic.example: 1.5
    services:
        connect:
            blocks:
                - g1: 24
-   lb:
        interfaces:
            alpha-edge-0.synthetic.example:
                old0:
                    ipv4: 203.0.113.200
`

func TestParseServicesLbInventoryReadsActiveEdgeInterfaces(t *testing.T) {
	inventory, err := ParseServicesLbInventory([]byte(servicesLbInventoryTestYaml))
	if err != nil {
		t.Fatal(err)
	}
	if inventory.Domain != "synthetic.example" {
		t.Fatalf("domain = %q", inventory.Domain)
	}
	want := map[string][]ServicesLbInterface{
		"alpha-edge-0": {
			// sorted by interface; an unset weight takes warp's default
			{Interface: "eno1", Ipv4: "192.0.2.11", DnsWeight: 150},
			{Interface: "eno2", Ipv4: "192.0.2.10", Ipv6: "2001:db8::10", DnsWeight: 10},
		},
		"alpha-edge-1": {
			{Interface: "eno1np0", Ipv6: "2001:db8::21", DnsWeight: ServicesLbDefaultDnsWeight},
		},
	}
	if !reflect.DeepEqual(inventory.Interfaces, want) {
		t.Fatalf("interfaces = %+v, want %+v", inventory.Interfaces, want)
	}
	if !reflect.DeepEqual(inventory.MoveWeights, map[string]float64{"alpha-edge-1": 1.5}) {
		t.Fatalf("move weights = %+v", inventory.MoveWeights)
	}
}

// Every configured host's addresses are its own, a host that is not an edge and
// a transparent interface included, and an earlier version's are not.
func TestServicesLbInventoryKnowsEveryHostAddress(t *testing.T) {
	inventory, err := ParseServicesLbInventory([]byte(servicesLbInventoryTestYaml))
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]bool{
		"192.0.2.10":          true,
		"::ffff:192.0.2.10":   true,
		"192.0.2.11":          true,
		"192.0.2.12":          false,
		"198.51.100.5":        true,
		"203.0.113.200":       false,
		"2001:db8::10":        true,
		"2001:db8::ffff":      true,
		"2001:db8:0:1::10":    false,
		"::ffff:198.51.100.6": false,
	} {
		if got := inventory.IsHostAddr(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: a host's address %t, want %t", address, got, want)
		}
	}
	if (&ServicesLbInventory{}).IsHostAddr(netip.MustParseAddr("192.0.2.10")) {
		t.Error("an empty inventory has a host's address")
	}
}

func TestParseServicesLbInventoryRefusesIncompleteDocuments(t *testing.T) {
	for _, document := range []string{
		// not yaml
		"versions: [",
		// no active version
		"domain: synthetic.example\nversions: []\n",
		// host names cannot be qualified without the domain
		"versions:\n-   lb:\n        interfaces: {}\n",
	} {
		if _, err := ParseServicesLbInventory([]byte(document)); err == nil {
			t.Fatalf("parsed %q", document)
		}
	}
}

func TestActiveEdgeLbInterfacesSkipsNonEdgeHostsAndInterfaces(t *testing.T) {
	byHost, err := ActiveEdgeLbInterfaces(" synthetic.example ", map[string]map[string]ServicesLbInterfaceConfig{
		"beta-edge-2.synthetic.example": {
			"a": {Ipv4: " 192.0.2.30 ", DnsWeight: 7},
			"b": {Transparent: true, Ipv4: "192.0.2.31"},
			"c": {},
		},
		// not an edge
		"beta-api-0.synthetic.example": {
			"a": {Ipv4: "192.0.2.40"},
		},
		// unqualified names keep their own name
		"gamma-edge-3": {
			"a": {Ipv6: "2001:db8::50"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]ServicesLbInterface{
		"beta-edge-2":  {{Interface: "a", Ipv4: "192.0.2.30", DnsWeight: 7}},
		"gamma-edge-3": {{Interface: "a", Ipv6: "2001:db8::50", DnsWeight: ServicesLbDefaultDnsWeight}},
	}
	if !reflect.DeepEqual(byHost, want) {
		t.Fatalf("interfaces = %+v, want %+v", byHost, want)
	}
}

// The sources an edge splits by port, and the sources connect's limits exempt,
// are read from the active version alone, through yaml anchors; an entry that
// is no prefix is left out, and a list of another shape is empty without
// failing the inventory.
func TestParseServicesLbInventoryReadsLocalFlowSources(t *testing.T) {
	document := `
domain: synthetic.example
default_rate_limit: &default_rate_limit
    requests_per_minute: 10
    exclude_subnets:
        - 192.0.2.0/27
        - not a prefix
        - "2001:db8:1::5/48"
versions:
-   lb:
        lb_alt_port_hash_sources:
            - 192.0.2.0/27
            - 198.51.100.64/26
        interfaces:
            alpha-edge-0.synthetic.example:
                eno1:
                    ipv4: 192.0.2.11
    services:
        connect:
            rate_limit: *default_rate_limit
        api:
            blocks:
                - g1: 1
-   lb:
        lb_alt_port_hash_sources:
            - 203.0.113.0/24
`
	inventory, err := ParseServicesLbInventory([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/27"), netip.MustParsePrefix("198.51.100.64/26")}; !reflect.DeepEqual(inventory.PortHashSources, want) {
		t.Fatalf("port hash sources = %v, want %v", inventory.PortHashSources, want)
	}
	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/27"), netip.MustParsePrefix("2001:db8:1::/48")}; !reflect.DeepEqual(inventory.ConnectRateLimitExcludes, want) {
		t.Fatalf("rate limit excludes = %v, want %v", inventory.ConnectRateLimitExcludes, want)
	}
	for _, c := range []struct {
		addr     string
		portHash bool
		exempt   bool
	}{
		{addr: "192.0.2.11", portHash: true, exempt: true},
		{addr: "::ffff:192.0.2.11", portHash: true, exempt: true},
		{addr: "192.0.2.40", portHash: false, exempt: false},
		{addr: "198.51.100.70", portHash: true, exempt: false},
		{addr: "2001:db8:1::9", portHash: false, exempt: true},
		{addr: "203.0.113.1", portHash: false, exempt: false},
	} {
		addr := netip.MustParseAddr(c.addr)
		if got := inventory.IsPortHashSource(addr); got != c.portHash {
			t.Errorf("%s is a port hash source = %t, want %t", addr, got, c.portHash)
		}
		if got := inventory.IsConnectRateLimitExempt(addr); got != c.exempt {
			t.Errorf("%s is exempt = %t, want %t", addr, got, c.exempt)
		}
	}

	for name, odd := range map[string]string{
		"a mapping of sources": strings.Replace(document, "        lb_alt_port_hash_sources:\n            - 192.0.2.0/27\n            - 198.51.100.64/26\n", "        lb_alt_port_hash_sources:\n            a: b\n", 1),
		"a connect list":       strings.Replace(document, "        connect:\n            rate_limit: *default_rate_limit\n", "        connect:\n            - g1\n", 1),
		"no lists":             servicesLbInventoryTestYaml,
	} {
		inventory, err := ParseServicesLbInventory([]byte(odd))
		if err != nil {
			t.Errorf("%s fails the inventory: %v", name, err)
			continue
		}
		if len(inventory.Interfaces) == 0 {
			t.Errorf("%s loses the interfaces", name)
		}
		if inventory.IsPortHashSource(netip.MustParseAddr("192.0.2.11")) && inventory.IsConnectRateLimitExempt(netip.MustParseAddr("192.0.2.11")) {
			t.Errorf("%s: both lists still name the address", name)
		}
	}
}
