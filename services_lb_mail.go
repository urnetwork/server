// Select mail routers from the same active interfaces for DNS and custom mail setup.
package server

import (
	"errors"
	"net/netip"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/yamlerror"
)

// The warp service W4 sends a router interface's TCP 25 to: mxedge's router
// (§19.5), as against mxedge-platform on rpt.bringyour.com's two interfaces.
const hostRouterService = "mxedge"

// What the router list reads of services.yml's active lb version: the
// version's stream services, and each interface's own, which override the
// version's port by port (warp's SetDefaultStreamPortServices).
type hostStreamServicesYaml struct {
	Domain   string `yaml:"domain"`
	Versions []struct {
		Lb struct {
			TcpStreamPortServices map[int]string `yaml:"tcp_stream_port_services"`
			Interfaces            map[string]map[string]struct {
				TcpStreamPortServices map[int]string `yaml:"tcp_stream_port_services"`
			} `yaml:"interfaces"`
		} `yaml:"lb"`
	} `yaml:"versions"`
}

// One public edge interface with its effective SMTP route.
type ServicesMailInterface struct {
	Host      string
	Interface string
	Ipv4      netip.Addr
	Ipv6      netip.Addr
	Router    bool
}

// Resolve the active version's interface overrides before selecting routers.
func ParseServicesMailInterfaces(servicesYaml []byte, routerPort int) ([]ServicesMailInterface, error) {
	inventory, err := ParseServicesLbInventory(servicesYaml)
	if err != nil {
		return nil, err
	}
	var streamServices hostStreamServicesYaml
	if err := yaml.Unmarshal(servicesYaml, &streamServices); err != nil {
		return nil, yamlerror.Decode("services.yml", servicesYaml, &streamServices, err)
	}
	if len(streamServices.Versions) == 0 {
		return nil, errors.New("services.yml: no active version")
	}
	active := &streamServices.Versions[0].Lb
	routerNames := map[[2]string]bool{}
	for configuredHost, configuredInterfaces := range active.Interfaces {
		host := ServicesLbHostName(streamServices.Domain, configuredHost)
		for interfaceName, configured := range configuredInterfaces {
			service, ok := configured.TcpStreamPortServices[routerPort]
			if !ok {
				service = active.TcpStreamPortServices[routerPort]
			}
			key := [2]string{host, interfaceName}
			if _, exists := routerNames[key]; exists {
				return nil, errors.New("services.yml: ambiguous mail interface")
			}
			routerNames[key] = service == hostRouterService
		}
	}
	interfaces := []ServicesMailInterface{}
	for host, hostInterfaces := range inventory.Interfaces {
		for _, lbInterface := range hostInterfaces {
			entry := ServicesMailInterface{Host: host, Interface: lbInterface.Interface}
			entry.Router = routerNames[[2]string{host, lbInterface.Interface}]
			if lbInterface.Ipv4 != "" {
				entry.Ipv4, err = netip.ParseAddr(lbInterface.Ipv4)
				if err != nil || !entry.Ipv4.Is4() {
					return nil, errors.New("services.yml: invalid mail IPv4 address")
				}
			}
			if lbInterface.Ipv6 != "" {
				entry.Ipv6, err = netip.ParseAddr(lbInterface.Ipv6)
				if err != nil || !entry.Ipv6.Is6() || entry.Ipv6.Is4In6() || entry.Ipv6.Zone() != "" {
					return nil, errors.New("services.yml: invalid mail IPv6 address")
				}
			}
			interfaces = append(interfaces, entry)
		}
	}
	return interfaces, nil
}
