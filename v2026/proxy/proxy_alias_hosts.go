package proxy

import (
	"slices"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The tunnel addresses whose registered WireGuard client is an alias host's
// proxy, after the last peer-set change.
var wgAliasPeersGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_alias_peers",
		Help:      "WireGuard clients of alias hosts registered on this instance",
	},
)

// The alias hosts' WireGuard clients the last delivery or full sync that held
// any could not register, because the host's own client, or another alias
// client, holds the tunnel address.
var wgAliasCollisionsGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "proxy",
		Name:      "wg_alias_collisions",
		Help:      "Alias host WireGuard clients not registered because their tunnel address is taken, as of the last delivery or full sync that held alias clients",
	},
)

func init() {
	prometheus.MustRegister(wgAliasPeersGauge)
	prometheus.MustRegister(wgAliasCollisionsGauge)
}

// The hosts whose WireGuard and OpenVPN clients this host also serves, its aliases
// (model.ProxyAliasHosts): the vault proxy_sizing.yml alias_hosts entry for
// this host, keyed like its go_memory_limit. Read once, when the process
// starts, as the Go memory limit is, so a change applies at each block's next
// start. The proxy client notification loads the aliases' clients of this
// block (proxy_client_notification.go), and the wg server keeps a tunnel
// address that one of this host's own clients holds for that client (server.go).
var hostProxyAliasHosts = sync.OnceValue(loadHostProxyAliasHosts)

func loadHostProxyAliasHosts() []string {
	host, err := server.Host()
	if err != nil {
		return nil
	}
	domain, _ := server.Domain()
	aliasHosts := model.LoadProxyAliasHosts().HostAliasHosts(host, domain)
	if 0 < len(aliasHosts) {
		glog.Infof("[proxy]%s: %s for %s = %v\n", model.ProxySizingResourceName, model.ProxyAliasHostsKey, host, aliasHosts)
	}
	return aliasHosts
}

// The aliases a process with this host's names serves: aliasHosts without the
// host's own names, which its own watches already read.
func servedAliasHosts(aliasHosts []string, ownHosts []string) []string {
	served := []string{}
	for _, aliasHost := range aliasHosts {
		if aliasHost == "" || slices.Contains(ownHosts, aliasHost) || slices.Contains(served, aliasHost) {
			continue
		}
		served = append(served, aliasHost)
	}
	return served
}
