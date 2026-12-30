package model

import (
	"maps"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The ports of a (host, block) whose proxies exist: the host's own when it is
// listed, and the block's when it is not. A host that joins the list with the
// same ports changes nothing. One with another port takes away that port alone,
// since nothing says which of the two an unlisted host has.
func TestServerProxyConfigBlockServicePorts(t *testing.T) {
	ports := testProxyAliasPorts()
	otherWg := maps.Clone(ports)
	otherWg["wg"] = 51821
	withoutWg := maps.Clone(ports)
	delete(withoutWg, "wg")
	otherBlock := map[string]int{"wg": 51830}

	type hosts = map[string]map[string]map[string]int
	for _, c := range []struct {
		name  string
		hosts hosts
		want  map[string]int
	}{
		{
			name:  "listed",
			hosts: hosts{testProxyAliasHost: {testProxyAliasBlock: otherWg}, testProxyServingHost: {testProxyAliasBlock: ports}},
			want:  otherWg,
		},
		{
			name:  "listed without a service the block has elsewhere",
			hosts: hosts{testProxyAliasHost: {testProxyAliasBlock: withoutWg}, testProxyServingHost: {testProxyAliasBlock: ports}},
			want:  withoutWg,
		},
		{
			name:  "not listed",
			hosts: hosts{testProxyServingHost: {testProxyAliasBlock: ports, "g2": otherBlock}},
			want:  ports,
		},
		{
			name:  "listed without the block",
			hosts: hosts{testProxyAliasHost: {"g2": otherBlock}, testProxyServingHost: {testProxyAliasBlock: ports}},
			want:  ports,
		},
		{
			name: "not listed, and a host with the same ports joins",
			hosts: hosts{
				testProxyServingHost: {testProxyAliasBlock: ports},
				"proxy-c.local.test": {testProxyAliasBlock: maps.Clone(ports)},
			},
			want: ports,
		},
		{
			name: "not listed, and a host joins with only another block",
			hosts: hosts{
				testProxyServingHost: {testProxyAliasBlock: ports},
				"proxy-c.local.test": {"g2": otherBlock},
			},
			want: ports,
		},
		{
			name: "not listed, and hosts with another WireGuard port join",
			hosts: hosts{
				testProxyServingHost: {testProxyAliasBlock: ports},
				"proxy-c.local.test": {testProxyAliasBlock: otherWg},
				"proxy-d.local.test": {testProxyAliasBlock: ports},
			},
			want: withoutWg,
		},
		{
			name:  "a block no listed host has",
			hosts: hosts{testProxyServingHost: {"g2": otherBlock}},
			want:  map[string]int{},
		},
		{
			name: "no hosts",
			want: map[string]int{},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			serverProxyConfig := ServerProxyConfig{Hosts: c.hosts}
			// map order differs from read to read
			for range 16 {
				connect.AssertEqual(t, serverProxyConfig.BlockServicePorts(testProxyAliasHost, testProxyAliasBlock), c.want)
			}
		})
	}
}

// The hosts that share a peer table with a host, from either side of an entry.
func TestProxyAliasHostsSharedHosts(t *testing.T) {
	aliasHosts := ProxyAliasHosts{
		testProxyServingHost: {testProxyAliasHost, "proxy-c.local.test"},
		"proxy-d.local.test": {"proxy-e.local.test"},
	}
	connect.AssertEqual(t, aliasHosts.SharedHosts(testProxyServingHost), []string{testProxyAliasHost, "proxy-c.local.test"})
	connect.AssertEqual(t, aliasHosts.SharedHosts(testProxyAliasHost), []string{testProxyServingHost, "proxy-c.local.test"})
	connect.AssertEqual(t, aliasHosts.SharedHosts("PROXY-E.local.test."), []string{"proxy-d.local.test"})
	connect.AssertEqual(t, len(aliasHosts.SharedHosts("proxy-f.local.test")), 0)
	connect.AssertEqual(t, len(ProxyAliasHosts(nil).SharedHosts(testProxyServingHost)), 0)

	// an alias that two hosts serve, while its names move from one to the other
	moving := ProxyAliasHosts{
		testProxyServingHost: {testProxyAliasHost},
		"proxy-c.local.test": {testProxyAliasHost},
	}
	connect.AssertEqual(t, moving.SharedHosts(testProxyAliasHost), []string{testProxyServingHost, "proxy-c.local.test"})
	connect.AssertEqual(t, moving.SharedHosts(testProxyServingHost), []string{testProxyAliasHost})
	// the map's lists are not changed
	connect.AssertEqual(t, aliasHosts[testProxyServingHost], []string{testProxyAliasHost, "proxy-c.local.test"})
}
