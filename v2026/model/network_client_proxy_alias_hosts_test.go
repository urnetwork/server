package model

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Synthetic hosts: a serving host and the alias whose WireGuard clients it
// also serves.
const (
	testProxyServingHost = "proxy-b.local.test"
	testProxyAliasHost   = "proxy-a.local.test"
	testProxyAliasBlock  = "g1"
)

func testProxyAliasPorts() map[string]int {
	return map[string]int{
		"socks": 11080,
		"http":  18080,
		"https": 18443,
		"api":   18444,
		"wg":    51820,
	}
}

// One host with one block, so the host and block an allocation draws are fixed.
func testProxyAliasServerConfig(host string, block string) ServerProxyConfig {
	serverProxyConfig := LoadServerProxyConfig()
	return ServerProxyConfig{
		Hosts: map[string]map[string]map[string]int{
			host: {block: testProxyAliasPorts()},
		},
		Secrets: serverProxyConfig.Secrets,
		Wg:      serverProxyConfig.Wg,
	}
}

// Replaces the tunnel address pool with n addresses from first, at the end of
// the sequence, which every random allocation start precedes, so an
// allocation takes the first free one in sequence order (see
// TestCreateProxyClient). Returns the first address.
func setTestProxyAliasIpv4Pool(t testing.TB, ctx context.Context, first string, n int) int64 {
	firstSequence := ProxyClientIpv4Count - n
	if firstSequence < (31*ProxyClientIpv4Count)/32 {
		t.Fatal("fixture must cover every allocation start")
	}
	firstIpv4 := Ipv4ToInt(netip.MustParseAddr(first))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM proxy_client_ipv4`))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO proxy_client_ipv4 (sequence_id, client_ipv4)
			SELECT $1::bigint + i, $2::bigint + i
			FROM generate_series(0, $3::integer - 1) AS fixture(i)
		`, firstSequence, firstIpv4, n))
	})
	return firstIpv4
}

func TestParseProxyAliasHosts(t *testing.T) {
	aliasHosts, err := ParseProxyAliasHosts(map[string]any{})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(aliasHosts), 0)

	aliasHosts, err = ParseProxyAliasHosts(map[string]any{
		"go_memory_limit": map[string]any{testProxyServingHost: "24576MiB"},
		ProxyAliasHostsKey: map[string]any{
			" Proxy-B.local.test. ": []any{
				"proxy-a.local.test",
				// the same host again, in another case and with a trailing dot
				"PROXY-A.local.test.",
				// a host is never its own alias
				"proxy-b.local.test",
				"",
				"proxy-0.local.test",
			},
			"proxy-c.local.test": []any{},
			"proxy-d.local.test": nil,
		},
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, aliasHosts, ProxyAliasHosts{
		testProxyServingHost: {"proxy-0.local.test", testProxyAliasHost},
	})

	for name, values := range map[string]map[string]any{
		"not a map":          {ProxyAliasHostsKey: []any{testProxyAliasHost}},
		"not a list":         {ProxyAliasHostsKey: map[string]any{testProxyServingHost: testProxyAliasHost}},
		"not a host name":    {ProxyAliasHostsKey: map[string]any{testProxyServingHost: []any{7}}},
		"an empty host name": {ProxyAliasHostsKey: map[string]any{" ": []any{testProxyAliasHost}}},
	} {
		aliasHosts, err := ParseProxyAliasHosts(values)
		if err == nil {
			t.Fatalf("%s: parsed as %v", name, aliasHosts)
		}
		connect.AssertEqual(t, len(aliasHosts), 0)
	}
}

func TestProxyAliasHostsHostAliasHosts(t *testing.T) {
	aliasHosts := ProxyAliasHosts{
		testProxyServingHost: {testProxyAliasHost},
	}
	// by its fully qualified name, as proxy.yml and the proxy_client rows name it
	connect.AssertEqual(t, aliasHosts.HostAliasHosts(testProxyServingHost, ""), []string{testProxyAliasHost})
	connect.AssertEqual(t, aliasHosts.HostAliasHosts("PROXY-B.local.test", "local.test"), []string{testProxyAliasHost})
	// by a process's short host name and its domain
	connect.AssertEqual(t, aliasHosts.HostAliasHosts("proxy-b", "local.test"), []string{testProxyAliasHost})
	connect.AssertEqual(t, len(aliasHosts.HostAliasHosts("proxy-b", "")), 0)
	connect.AssertEqual(t, len(aliasHosts.HostAliasHosts(testProxyAliasHost, "local.test")), 0)
	connect.AssertEqual(t, len(ProxyAliasHosts(nil).HostAliasHosts(testProxyServingHost, "local.test")), 0)

	// a copy: the caller cannot change the map's list
	hostAliasHosts := aliasHosts.HostAliasHosts(testProxyServingHost, "")
	hostAliasHosts[0] = "changed.local.test"
	connect.AssertEqual(t, aliasHosts[testProxyServingHost], []string{testProxyAliasHost})
}

// The vault's proxy_sizing.yml as the api and the proxy read it. A malformed
// entry is no aliases, so the hosts serve only their own clients.
func TestLoadProxyAliasHostsFromVault(t *testing.T) {
	func() {
		pop := server.Vault.PushSimpleResource(ProxySizingResourceName, []byte(fmt.Sprintf(
			"go_memory_limit:\n  %s: 24576MiB\nalias_hosts:\n  %s:\n    - %s\n",
			testProxyServingHost,
			testProxyServingHost,
			testProxyAliasHost,
		)))
		defer pop()
		connect.AssertEqual(t, LoadProxyAliasHosts(), ProxyAliasHosts{
			testProxyServingHost: {testProxyAliasHost},
		})
	}()

	func() {
		pop := server.Vault.PushSimpleResource(ProxySizingResourceName, []byte(fmt.Sprintf(
			"go_memory_limit:\n  %s: 24576MiB\n",
			testProxyServingHost,
		)))
		defer pop()
		connect.AssertEqual(t, len(LoadProxyAliasHosts()), 0)
	}()

	func() {
		pop := server.Vault.PushSimpleResource(ProxySizingResourceName, []byte(fmt.Sprintf(
			"alias_hosts:\n  - %s\n",
			testProxyAliasHost,
		)))
		defer pop()
		connect.AssertEqual(t, len(LoadProxyAliasHosts()), 0)
	}()
}

// Root cause: the allocator chose a WireGuard tunnel address free on the
// client's own (host, block) only. A host that also serves an alias's clients
// (ProxyAliasHosts) holds both sets of peers in one table keyed by tunnel
// address, so a new client given an address an alias client uses would take
// that client's peer, or lose its own. The allocator must skip the addresses
// the host's aliases use in the block, and nothing else.
func TestCreateProxyClientSkipsAliasTunnelAddresses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		firstIpv4 := setTestProxyAliasIpv4Pool(t, ctx, "10.254.0.1", 4)
		address := func(i int64) netip.Addr {
			return IntToIpv4(firstIpv4 + i)
		}

		allocate := func(serverProxyConfig ServerProxyConfig, proxyAliasHosts ProxyAliasHosts) *ProxyClient {
			proxyDeviceConfig := &ProxyDeviceConfig{}
			proxyDeviceConfig.ClientId = server.NewId()
			err := CreateProxyDeviceConfig(ctx, proxyDeviceConfig)
			connect.AssertEqual(t, err, nil)
			var proxyClient *ProxyClient
			server.Tx(ctx, func(tx server.PgTx) {
				proxyClient, err = createProxyClientInTx(
					ctx,
					tx,
					serverProxyConfig,
					proxyAliasHosts,
					proxyDeviceConfig.ProxyId,
					proxyDeviceConfig.ClientId,
					proxyDeviceConfig.InstanceId,
					CreateProxyClientOptions{EnableWg: true},
				)
			})
			connect.AssertEqual(t, err, nil)
			if proxyClient == nil || proxyClient.WgConfig == nil {
				t.Fatal("WireGuard-enabled client has no WireGuard config")
			}
			return proxyClient
		}

		// the alias host's clients, placed before its names moved to the
		// serving host, hold the first two addresses of the block
		aliasConfig := testProxyAliasServerConfig(testProxyAliasHost, testProxyAliasBlock)
		connect.AssertEqual(t, allocate(aliasConfig, nil).WgConfig.ClientIpv4, address(0))
		connect.AssertEqual(t, allocate(aliasConfig, nil).WgConfig.ClientIpv4, address(1))

		servingConfig := testProxyAliasServerConfig(testProxyServingHost, testProxyAliasBlock)
		proxyAliasHosts := ProxyAliasHosts{testProxyServingHost: {testProxyAliasHost}}

		// the serving host's new clients take the addresses no alias client uses
		first := allocate(servingConfig, proxyAliasHosts)
		connect.AssertEqual(t, first.ProxyHost, testProxyServingHost)
		connect.AssertEqual(t, first.Block, testProxyAliasBlock)
		if first.WgConfig.ClientIpv4 == address(0) || first.WgConfig.ClientIpv4 == address(1) {
			t.Fatalf("the serving host's client got %s, an address its alias's client uses in block %s", first.WgConfig.ClientIpv4, testProxyAliasBlock)
		}
		connect.AssertEqual(t, first.WgConfig.ClientIpv4, address(2))
		connect.AssertEqual(t, allocate(servingConfig, proxyAliasHosts).WgConfig.ClientIpv4, address(3))

		// unchanged without an alias entry: another host's addresses stay free
		// for a host that does not serve it
		otherConfig := testProxyAliasServerConfig("proxy-c.local.test", testProxyAliasBlock)
		connect.AssertEqual(t, allocate(otherConfig, proxyAliasHosts).WgConfig.ClientIpv4, address(0))

		// and an alias's addresses in another block do not apply
		otherBlockConfig := testProxyAliasServerConfig(testProxyServingHost, "g2")
		connect.AssertEqual(t, allocate(otherBlockConfig, proxyAliasHosts).WgConfig.ClientIpv4, address(0))
	})
}

// The WireGuard clients of a (host, block) that a serving host loads for an
// alias: rows with a tunnel address whose client is active, and no others of a
// block without OpenVPN profiles.
func TestGetActiveProxyTunnelClients(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setTestProxyAliasIpv4Pool(t, ctx, "10.253.0.1", 64)

		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, fmt.Sprintf("aliastest-%s", networkId), server.NewId())

		create := func(host string, block string, enableWg bool) *ProxyClient {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "aliastest", "aliastest")
			proxyDeviceConfig := &ProxyDeviceConfig{}
			proxyDeviceConfig.ClientId = clientId
			err := CreateProxyDeviceConfig(ctx, proxyDeviceConfig)
			connect.AssertEqual(t, err, nil)
			var proxyClient *ProxyClient
			server.Tx(ctx, func(tx server.PgTx) {
				proxyClient, err = createProxyClientInTx(
					ctx,
					tx,
					testProxyAliasServerConfig(host, block),
					nil,
					proxyDeviceConfig.ProxyId,
					proxyDeviceConfig.ClientId,
					proxyDeviceConfig.InstanceId,
					CreateProxyClientOptions{EnableWg: enableWg},
				)
			})
			connect.AssertEqual(t, err, nil)
			return proxyClient
		}

		wgA := create(testProxyAliasHost, testProxyAliasBlock, true)
		wgB := create(testProxyAliasHost, testProxyAliasBlock, true)
		// no WireGuard config: not a peer
		create(testProxyAliasHost, testProxyAliasBlock, false)
		// another block and another host
		create(testProxyAliasHost, "g2", true)
		create(testProxyServingHost, testProxyAliasBlock, true)
		// a deactivated client's proxy is dead for good
		deactivated := create(testProxyAliasHost, testProxyAliasBlock, true)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET active = false WHERE client_id = $1`,
				deactivated.ClientId,
			))
		})

		proxyClients, maxChangeId, err := GetActiveProxyTunnelClients(ctx, testProxyAliasHost, testProxyAliasBlock)
		connect.AssertEqual(t, err, nil)
		// the newest change of the host and block, whose client is not in the set
		connect.AssertEqual(t, maxChangeId, testLatestProxyClientChangeId(ctx, deactivated.ProxyId))
		proxyIds := []server.Id{}
		for proxyId, proxyClient := range proxyClients {
			connect.AssertEqual(t, proxyId, proxyClient.ProxyId)
			connect.AssertEqual(t, proxyClient.ProxyHost, testProxyAliasHost)
			connect.AssertEqual(t, proxyClient.Block, testProxyAliasBlock)
			if proxyClient.WgConfig == nil {
				t.Fatalf("proxy %s has no WireGuard config", proxyId)
			}
			proxyIds = append(proxyIds, proxyId)
		}
		slices.SortFunc(proxyIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		want := []server.Id{wgA.ProxyId, wgB.ProxyId}
		slices.SortFunc(want, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		connect.AssertEqual(t, proxyIds, want)
		connect.AssertEqual(t, proxyClients[wgA.ProxyId].WgConfig.ClientIpv4, wgA.WgConfig.ClientIpv4)

		// an alias with no clients in the block
		proxyClients, maxChangeId, err = GetActiveProxyTunnelClients(ctx, "proxy-e.local.test", testProxyAliasBlock)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(proxyClients), 0)
		connect.AssertEqual(t, maxChangeId, int64(0))
	})
}

// Root cause: a serving host's read of an alias's clients had the WireGuard ones
// alone, so an alias's OpenVPN profiles were refused on the serving host. The
// read must have the proxies with a profile, each with its profiles.
func TestGetActiveProxyTunnelClientsHaveOpenVpnProfiles(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		hostBlock := requireTestProxyWgHostBlock(t, LoadServerProxyConfig().Hosts)
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		openVpn := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		wg := createTestWgProxy(t, userSession, true)
		// neither WireGuard nor OpenVPN
		createTestOpenVpnProxy(t, userSession, &ProxyConfig{})

		proxyClients, _, err := GetActiveProxyTunnelClients(ctx, hostBlock.host, hostBlock.block)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(proxyClients), 2)
		now := server.NowUtc()
		openVpnClient := proxyClients[openVpn.ProxyConfigResult.ProxyId]
		if openVpnClient == nil || !openVpnClient.OpenVpnProfilesLoaded() {
			t.Fatal("the read lacks the OpenVPN proxy's profiles")
		}
		profiles := openVpnClient.HostOpenVpnProfiles(now)
		if len(profiles) != 1 || profiles[0].ProfileId != openVpn.ProxyConfigResult.OpenVpnProfile.ProfileId {
			t.Fatalf("the read has %d profiles of the OpenVPN proxy, want its own", len(profiles))
		}
		connect.AssertEqual(t, len(openVpnClient.HostWgPeers(now)), 0)
		wgClient := proxyClients[wg.ProxyConfigResult.ProxyId]
		if wgClient == nil {
			t.Fatal("the read lacks the WireGuard proxy")
		}
		connect.AssertEqual(t, len(wgClient.HostWgPeers(now)), 1)
		connect.AssertEqual(t, len(wgClient.HostOpenVpnProfiles(now)), 0)
	})
}
