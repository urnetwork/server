package server

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026/yamlerror"
)

// The public edge inventory of the active vault `services.yml` version: each
// edge host's interfaces that clients reach, from `versions[0].lb.interfaces`.
// The monitor probes these addresses and connect points server-directed moves
// at them (connect/MOVE.md §2.6, D17), so both read the inventory through the
// rules here. Older versions are ignored because they keep historical interface
// identities. A host is an edge when its name holds "-edge-". An interface
// marked transparent, or with no address, is not one clients reach.
//
// `versions[0].lb.move_weights` optionally maps a configured host to its move
// capacity weight (D3, D17). It sits beside `interfaces` rather than inside a
// host's entry, where warp would read it as an interface.
//
// Two lists say how an edge treats a dial from the edge itself, whose source
// address is the edge's own (edgeplacement local.go):
// `versions[0].lb.lb_alt_port_hash_sources`, the sources whose new tcp flows
// the lb splits over a host's connect blocks by port as well as address, and
// `versions[0].services.connect.rate_limit.exclude_subnets`, the sources
// connect's per-address limits exempt. They are optional, and one that does
// not parse reads as empty, so neither ever fails the inventory.

// warp's `dns_weight` when an interface sets none (warp services.DefaultDnsWeight)
const ServicesLbDefaultDnsWeight = 100

// One configured lb interface, the fields the inventory reads.
type ServicesLbInterfaceConfig struct {
	Ipv4        string `yaml:"ipv4"`
	Ipv6        string `yaml:"ipv6"`
	DnsWeight   int    `yaml:"dns_weight"`
	Transparent bool   `yaml:"transparent"`
}

// One public interface of an edge host.
type ServicesLbInterface struct {
	Interface string
	// empty when the interface has no address of the family
	Ipv4 string
	Ipv6 string
	// the weight of the interface's records in the route53 weighted sets,
	// ServicesLbDefaultDnsWeight when unset
	DnsWeight int
}

// The edge inventory of one services.yml.
type ServicesLbInventory struct {
	Domain string
	// inventory host -> its public interfaces, sorted by interface name
	Interfaces map[string][]ServicesLbInterface
	// inventory host -> its configured move weight, for the hosts that set one
	MoveWeights map[string]float64
	// the public addresses of every configured host, one that is not an edge
	// included: an ipv4 address, and the /64 of an ipv6 one
	HostPrefixes []netip.Prefix
	// the sources whose new tcp flows an edge splits over its connect blocks by
	// port as well as address
	PortHashSources []netip.Prefix
	// the sources connect's per-address limits exempt
	ConnectRateLimitExcludes []netip.Prefix
}

// Whether an edge splits new tcp flows from addr over its connect blocks by
// port. Without it every flow from addr lands on one block.
func (self *ServicesLbInventory) IsPortHashSource(addr netip.Addr) bool {
	return servicesLbPrefixesContain(self.PortHashSources, addr)
}

// Whether connect's per-address limits exempt addr.
func (self *ServicesLbInventory) IsConnectRateLimitExempt(addr netip.Addr) bool {
	return servicesLbPrefixesContain(self.ConnectRateLimitExcludes, addr)
}

// Whether addr is a configured host's.
func (self *ServicesLbInventory) IsHostAddr(addr netip.Addr) bool {
	return servicesLbPrefixesContain(self.HostPrefixes, addr)
}

func servicesLbPrefixesContain(prefixes []netip.Prefix, addr netip.Addr) bool {
	addr = addr.Unmap()
	return slices.ContainsFunc(prefixes, func(prefix netip.Prefix) bool {
		return prefix.Contains(addr)
	})
}

// The narrow view of services.yml the inventory reads.
type servicesLbInventoryYaml struct {
	Domain   string `yaml:"domain"`
	Versions []struct {
		Lb struct {
			Interfaces  map[string]map[string]ServicesLbInterfaceConfig `yaml:"interfaces"`
			MoveWeights map[string]float64                              `yaml:"move_weights"`
		} `yaml:"lb"`
	} `yaml:"versions"`
}

// The optional lists of services.yml that say how an edge treats a dial from
// itself.
type servicesLbLocalYaml struct {
	Versions []struct {
		Lb struct {
			PortHashSources []string `yaml:"lb_alt_port_hash_sources"`
		} `yaml:"lb"`
		Services struct {
			Connect struct {
				RateLimit struct {
					ExcludeSubnets []string `yaml:"exclude_subnets"`
				} `yaml:"rate_limit"`
			} `yaml:"connect"`
		} `yaml:"services"`
	} `yaml:"versions"`
}

// The prefixes of a list. An entry that is not a prefix is left out.
func parseServicesLbPrefixes(entries []string) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, entry := range entries {
		if prefix, err := netip.ParsePrefix(strings.TrimSpace(entry)); err == nil {
			prefixes = append(prefixes, prefix.Masked())
		}
	}
	return prefixes
}

// The prefixes of every configured host's addresses, sorted. An entry that is
// not an address is left out.
func servicesLbHostPrefixes(configured map[string]map[string]ServicesLbInterfaceConfig) []netip.Prefix {
	prefixes := []netip.Prefix{}
	for _, interfaces := range configured {
		for _, interfaceConfig := range interfaces {
			for _, address := range []string{interfaceConfig.Ipv4, interfaceConfig.Ipv6} {
				addr, err := netip.ParseAddr(strings.TrimSpace(address))
				if err != nil {
					continue
				}
				addr = addr.Unmap()
				bits := addr.BitLen()
				if addr.Is6() {
					bits = 64
				}
				prefixes = append(prefixes, netip.PrefixFrom(addr, bits).Masked())
			}
		}
	}
	slices.SortFunc(prefixes, func(a netip.Prefix, b netip.Prefix) int {
		return a.Addr().Compare(b.Addr())
	})
	return slices.Compact(prefixes)
}

// The inventory name of a configured lb host: the configured name without the
// services domain.
func ServicesLbHostName(domain string, configuredHost string) string {
	return strings.TrimSuffix(configuredHost, "."+strings.TrimSpace(domain))
}

// Each edge host's public interfaces, by inventory host. configured is the
// active version's `lb.interfaces`.
func ActiveEdgeLbInterfaces(
	domain string,
	configured map[string]map[string]ServicesLbInterfaceConfig,
) (map[string][]ServicesLbInterface, error) {
	if strings.TrimSpace(domain) == "" {
		return nil, fmt.Errorf("services.yml: domain is required for public LB inventory")
	}

	byHost := map[string][]ServicesLbInterface{}
	for configuredHost, interfaces := range configured {
		host := ServicesLbHostName(domain, configuredHost)
		if !strings.Contains(host, "-edge-") {
			continue
		}
		for interfaceName, interfaceConfig := range interfaces {
			if interfaceConfig.Transparent {
				continue
			}
			ipv4 := strings.TrimSpace(interfaceConfig.Ipv4)
			ipv6 := strings.TrimSpace(interfaceConfig.Ipv6)
			if ipv4 == "" && ipv6 == "" {
				continue
			}
			dnsWeight := interfaceConfig.DnsWeight
			if dnsWeight == 0 {
				dnsWeight = ServicesLbDefaultDnsWeight
			}
			byHost[host] = append(byHost[host], ServicesLbInterface{
				Interface: interfaceName,
				Ipv4:      ipv4,
				Ipv6:      ipv6,
				DnsWeight: dnsWeight,
			})
		}
	}
	for host := range byHost {
		sort.Slice(byHost[host], func(i, j int) bool {
			return byHost[host][i].Interface < byHost[host][j].Interface
		})
	}
	return byHost, nil
}

// Parses the edge inventory of a services.yml document.
func ParseServicesLbInventory(servicesYamlBytes []byte) (*ServicesLbInventory, error) {
	var services servicesLbInventoryYaml
	if err := yaml.Unmarshal(servicesYamlBytes, &services); err != nil {
		return nil, yamlerror.Decode("services.yml", servicesYamlBytes, &services, err)
	}
	if len(services.Versions) == 0 {
		return nil, fmt.Errorf("services.yml: no active version")
	}
	active := services.Versions[0].Lb
	interfaces, err := ActiveEdgeLbInterfaces(services.Domain, active.Interfaces)
	if err != nil {
		return nil, err
	}
	moveWeights := map[string]float64{}
	for configuredHost, moveWeight := range active.MoveWeights {
		moveWeights[ServicesLbHostName(services.Domain, configuredHost)] = moveWeight
	}
	inventory := &ServicesLbInventory{
		Domain:       strings.TrimSpace(services.Domain),
		Interfaces:   interfaces,
		MoveWeights:  moveWeights,
		HostPrefixes: servicesLbHostPrefixes(active.Interfaces),
	}
	// apart from the document above, so a list of another shape leaves the
	// lists empty and the inventory whole
	var local servicesLbLocalYaml
	if err := yaml.Unmarshal(servicesYamlBytes, &local); err == nil && 0 < len(local.Versions) {
		inventory.PortHashSources = parseServicesLbPrefixes(local.Versions[0].Lb.PortHashSources)
		inventory.ConnectRateLimitExcludes = parseServicesLbPrefixes(local.Versions[0].Services.Connect.RateLimit.ExcludeSubnets)
	}
	return inventory, nil
}
