package model

import (
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026"
)

// The proxy hosts of proxy.yml as they answer for a proxy that exists.
//
// A process reads proxy.yml once (LoadServerProxyConfig) and creates proxies on
// the hosts it read then, so a new host takes proxies from one restarted api
// block after another. A proxy on the new host is every api process's to answer
// for from its first minute on, though: the list shows its ports, and its
// WireGuard config and OpenVPN profile are renewed there. So a host the process
// doesn't know is looked up in proxy.yml as it is now. What that finds answers
// for the host's proxies only: no proxy is created on it.

// How long the hosts read again stand before an unknown host reads them once
// more.
const serverProxyHostsReadInterval = time.Minute

// Reads proxy.yml as it is now. A variable, so that a test can hold it still.
var readServerProxyConfig = func() (ServerProxyConfig, error) {
	resource, err := server.Vault.SimpleResource("proxy.yml")
	if err != nil {
		return ServerProxyConfig{}, err
	}
	proxyConfigBytes, err := resource.BytesE()
	if err != nil {
		return ServerProxyConfig{}, err
	}
	return decodeServerProxyConfig(proxyConfigBytes)
}

// The last proxy.yml an unknown host made the process read.
type serverProxyConfigAgain struct {
	stateLock   sync.Mutex
	proxyConfig ServerProxyConfig
	readTime    time.Time
}

var serverProxyConfigReadAgain = &serverProxyConfigAgain{}

// The config read again, read once more when the last read is older than
// serverProxyHostsReadInterval. A read that fails keeps the hosts of the one
// before and counts as a read. Holds the lock while it reads, so requests that
// ask at the same time share one read.
func (self *serverProxyConfigAgain) current(now time.Time) ServerProxyConfig {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.readTime.IsZero() || serverProxyHostsReadInterval <= now.Sub(self.readTime) {
		self.readTime = now
		if proxyConfig, err := readServerProxyConfig(); err != nil {
			glog.Errorf("[proxy]could not read the proxy hosts again: %s\n", err)
		} else {
			self.proxyConfig = proxyConfig
		}
	}
	return self.proxyConfig
}

// The config that answers for the proxies of the host's block, and the block's
// ports by service: the config the process created its proxies from, or, for a
// block that one lacks, proxy.yml as it is now. false when neither has it.
func serverProxyConfigOfHost(proxyHost string, block string) (ServerProxyConfig, map[string]int, bool) {
	proxyConfig := LoadServerProxyConfig()
	if servicePorts, ok := proxyConfig.Hosts[proxyHost][block]; ok {
		return proxyConfig, servicePorts, true
	}
	proxyConfig = serverProxyConfigReadAgain.current(server.NowUtc())
	servicePorts, ok := proxyConfig.Hosts[proxyHost][block]
	return proxyConfig, servicePorts, ok
}
