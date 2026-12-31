package model

// Alias hosts: a proxy host can also serve the WireGuard and OpenVPN clients of
// other proxy hosts, its aliases. An alias is a proxy host whose public names now
// resolve to the serving host, such as a host that takes no new proxy clients
// and is being retired. Its SOCKS, HTTP, HTTPS and api clients need nothing
// more, since every proxy host serves any signed proxy id. Its WireGuard and
// OpenVPN clients do, because a host restores the WireGuard peers and OpenVPN
// profiles of the proxy_client rows that name it.
//
// The vault's proxy_sizing.yml lists the aliases of each serving host, keyed
// by the serving host's fully qualified name as go_memory_limit is:
//
//	alias_hosts:
//	  proxy-b.example.com:
//	    - proxy-a.example.com
//
// Each alias names a proxy host exactly as its proxy_client rows do
// (proxy_client.proxy_host). The serving host's proxy processes load each
// alias's tunnel clients of their own block next to their own
// (proxy/proxy_client_notification.go), and a tunnel address one of the host's
// own clients holds stays its own (proxy/server.go). New WireGuard configs of
// the serving host and of its aliases get only tunnel addresses none of the
// others uses in the same block (allocateProxyClientIpv4InTx). An alias takes
// no new clients, but the ones it has can get new configs: the serving host
// gives the word for the alias that it sets shared secrets and serves OpenVPN
// (proxy/server.go AnnounceSecretCapability, proxy/openvpn_server.go
// AnnounceCapability), and follows the alias's changes. A serving host with no
// entry serves only its own clients, as before.

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// The vault resource that sizes the proxy hosts, and its alias key.
const (
	ProxySizingResourceName = "proxy_sizing.yml"
	ProxyAliasHostsKey      = "alias_hosts"
)

// Serving host -> its alias hosts, each list sorted and without duplicates.
type ProxyAliasHosts map[string][]string

// The aliases of a serving host: by its name as given, or, for a name without
// a domain, by its fully qualified name. A copy, sorted.
func (self ProxyAliasHosts) HostAliasHosts(host string, domain string) []string {
	if len(self) == 0 {
		return nil
	}
	host = normalizeProxyHostName(host)
	if aliasHosts, ok := self[host]; ok {
		return slices.Clone(aliasHosts)
	}
	domain = normalizeProxyHostName(domain)
	if domain != "" && host != "" && !strings.Contains(host, ".") {
		if aliasHosts, ok := self[host+"."+domain]; ok {
			return slices.Clone(aliasHosts)
		}
	}
	return nil
}

// SharedHosts lists the other hosts whose WireGuard clients share a peer table
// with the host's: a serving host's aliases, and, for an alias, its serving host
// and that host's other aliases. Sorted.
func (self ProxyAliasHosts) SharedHosts(host string) []string {
	host = normalizeProxyHostName(host)
	sharedHosts := []string{}
	for servingHost, aliasHosts := range self {
		if servingHost != host && !slices.Contains(aliasHosts, host) {
			continue
		}
		for _, sharedHost := range append([]string{servingHost}, aliasHosts...) {
			if sharedHost != host {
				sharedHosts = append(sharedHosts, sharedHost)
			}
		}
	}
	slices.Sort(sharedHosts)
	return slices.Compact(sharedHosts)
}

// Host names compare in lower case, without surrounding space or a trailing
// dot.
func normalizeProxyHostName(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

// ParseProxyAliasHosts reads the alias_hosts entry of a parsed
// proxy_sizing.yml. A missing entry is no aliases. An entry that is not a map
// of host names to lists of host names is an error, and none of it is used.
// A serving host listed as its own alias, an empty name and a repeated name
// are dropped.
func ParseProxyAliasHosts(values map[string]any) (ProxyAliasHosts, error) {
	entry, present := values[ProxyAliasHostsKey]
	if !present || entry == nil {
		return nil, nil
	}
	hostValues, ok := entry.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must map hosts to lists of hosts, not %T", ProxyAliasHostsKey, entry)
	}
	aliasHosts := ProxyAliasHosts{}
	for hostKey, aliasesValue := range hostValues {
		host := normalizeProxyHostName(hostKey)
		if host == "" {
			return nil, fmt.Errorf("%s has an empty host name", ProxyAliasHostsKey)
		}
		var aliasValues []any
		switch v := aliasesValue.(type) {
		case nil:
		case []any:
			aliasValues = v
		default:
			return nil, fmt.Errorf("%s for %s must be a list of hosts, not %T", ProxyAliasHostsKey, hostKey, aliasesValue)
		}
		aliases := []string{}
		for _, aliasValue := range aliasValues {
			aliasText, ok := aliasValue.(string)
			if !ok {
				return nil, fmt.Errorf("%s for %s lists %v (%T), which is not a host name", ProxyAliasHostsKey, hostKey, aliasValue, aliasValue)
			}
			alias := normalizeProxyHostName(aliasText)
			if alias == "" || alias == host || slices.Contains(aliases, alias) {
				continue
			}
			aliases = append(aliases, alias)
		}
		if len(aliases) == 0 {
			continue
		}
		slices.Sort(aliases)
		if previous, ok := aliasHosts[host]; ok {
			// two keys that differ only in case or a trailing dot
			aliases = slices.Compact(slices.Sorted(slices.Values(append(previous, aliases...))))
		}
		aliasHosts[host] = aliases
	}
	if len(aliasHosts) == 0 {
		return nil, nil
	}
	return aliasHosts, nil
}

// LoadProxyAliasHosts reads the alias hosts from the vault's
// proxy_sizing.yml on each call, so a change applies to the next read. A
// missing resource is no aliases. An unreadable or malformed one is logged and
// is also no aliases: the hosts then serve only their own clients, as before
// aliases existed.
func LoadProxyAliasHosts() ProxyAliasHosts {
	resource, err := server.Vault.SimpleResource(ProxySizingResourceName)
	if err != nil {
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[proxy]%s is unreadable; no alias hosts (%s)\n", ProxySizingResourceName, err)
		}
		return nil
	}
	values, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[proxy]%s does not parse; no alias hosts (%s)\n", ProxySizingResourceName, err)
		return nil
	}
	aliasHosts, err := ParseProxyAliasHosts(values)
	if err != nil {
		glog.Errorf("[proxy]%s: %s; no alias hosts\n", ProxySizingResourceName, err)
		return nil
	}
	return aliasHosts
}
