package model

// The WireGuard and OpenVPN proxies of a host that proxy.yml no longer lists,
// against the database. The list says where new proxies go. The host's proxies
// stay, the host or the one that serves its clients goes on giving its word, and
// they get new configs and profiles as before.

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/proxy/v2026"

	"github.com/urnetwork/server/v2026"
)

// Lists other proxy hosts until restore, for the process and in proxy.yml as it
// is now, with the signing secrets and the WireGuard key as they are.
func setTestProxyHosts(hosts map[string]map[string]map[string]int) (restore func()) {
	loadServerProxyConfig, readAgain := LoadServerProxyConfig, serverProxyConfigReadAgain
	serverProxyConfig := loadServerProxyConfig()
	serverProxyConfig.Hosts = hosts
	serverProxyConfigBytes, err := yaml.Marshal(&serverProxyConfig)
	server.Raise(err)
	pop := server.Vault.PushSimpleResource("proxy.yml", serverProxyConfigBytes)
	LoadServerProxyConfig = func() ServerProxyConfig { return serverProxyConfig }
	serverProxyConfigReadAgain = &serverProxyConfigAgain{}
	return func() {
		LoadServerProxyConfig, serverProxyConfigReadAgain = loadServerProxyConfig, readAgain
		pop()
	}
}

// Root cause: a new config needed its proxy's host in proxy.yml, which lists the
// hosts that take new proxies. A host taken off the list went on running and
// giving its word, but its proxies' new configs were refused for good. They must
// get one, for the same host and with the port the block has.
func TestCreateProxyWgConfigOnAHostThatIsNotListed(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		ports := LoadServerProxyConfig().Hosts[hostBlock.host][hostBlock.block]

		for what, created := range map[string]*AuthNetworkClientResult{
			"a config with a secret":    createTestWgProxy(t, userSession, true),
			"a config without a secret": createTestWgProxyWithoutSecret(t, userSession),
		} {
			func() {
				defer setTestProxyHosts(map[string]map[string]map[string]int{
					testProxyServingHost: {hostBlock.block: ports},
				})()
				made, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *created.ClientId}, userSession, DefaultProxyWgSettings())
				if err != nil || made.Error != nil || made.WgConfig == nil {
					t.Fatalf("%s: the new config was refused: %v %+v", what, err, made.Error)
				}
				if made.WgConfig.WgProxyPort != ports["wg"] {
					t.Fatalf("%s: the new config has port %d, want %d", what, made.WgConfig.WgProxyPort, ports["wg"])
				}
				if endpoint := fmt.Sprintf("Endpoint = %s:%d\n", hostBlock.host, ports["wg"]); !strings.Contains(made.WgConfig.Config, endpoint) {
					t.Fatalf("%s: the new config does not have the line %q", what, endpoint)
				}
				if made.PreviousExpireTime == nil {
					t.Fatalf("%s: the config used until now ended at once", what)
				}
				listed, _ := testListedWgProxy(t, userSession, *created.ClientId)
				if listed.ProxyHost != hostBlock.host || listed.Block != hostBlock.block ||
					listed.WgConfig == nil || listed.WgConfig.ClientPublicKey != made.WgConfig.ClientPublicKey ||
					listed.WgConfig.WgProxyPort != ports["wg"] {
					t.Fatalf("%s: listed %s %s %v", what, listed.ProxyHost, listed.Block, listed.WgConfig)
				}
			}()
			// the host reads both configs' peers
			if peers := testProxyWgHostPeers(t, ctx, hostBlock, created.ProxyConfigResult.ProxyId, server.NowUtc()); len(peers) != 2 {
				t.Fatalf("%s: the host reads %d peers, want 2", what, len(peers))
			}
		}
	})
}

// Root cause: the list took a proxy's port from its host's entry in proxy.yml,
// so the proxies of a host that is not listed showed port 0.
func TestNetworkClientsShowThePortOfAHostThatIsNotListed(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		ports := LoadServerProxyConfig().Hosts[hostBlock.host][hostBlock.block]
		created := createTestWgProxy(t, userSession, true)

		defer setTestProxyHosts(map[string]map[string]map[string]int{
			testProxyServingHost: {hostBlock.block: ports},
		})()
		listed, _ := testListedWgProxy(t, userSession, *created.ClientId)
		if listed.WgConfig == nil {
			t.Fatal("the proxy is listed without its config")
		}
		if listed.WgConfig.WgProxyPort != ports["wg"] {
			t.Fatalf("the list shows port %d, want %d", listed.WgConfig.WgProxyPort, ports["wg"])
		}
	})
}

// What stays refused, with the answer that a config cannot be made right now and
// nothing changed: a host that is gone, whose word ended, and a host whose port
// is not known. Then a host joins the list with the block's port, and the new
// config is made.
func TestCreateProxyWgConfigRefusesAHostThatIsNotListed(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		ports := LoadServerProxyConfig().Hosts[hostBlock.host][hostBlock.block]
		created := createTestWgProxy(t, userSession, true)
		proxyId := created.ProxyConfigResult.ProxyId
		before := testProxyWgRows(ctx, proxyId)
		args := &ProxyWgConfigArgs{ClientId: *created.ClientId}

		type hosts = map[string]map[string]map[string]int
		refuse := func(what string, listed hosts) {
			t.Helper()
			defer setTestProxyHosts(listed)()
			result, err := CreateProxyWgConfig(args, userSession, DefaultProxyWgSettings())
			if err != nil || result.WgConfig != nil || result.Error == nil || !result.Error.Unavailable || result.Error.Message == "" {
				t.Fatalf("%s: %v %+v", what, err, result.Error)
			}
			if after := testProxyWgRows(ctx, proxyId); len(after) != len(before) || after[0].clientPublicKey != before[0].clientPublicKey {
				t.Fatalf("%s: the refusal changed the proxy", what)
			}
		}

		otherPort := maps.Clone(ports)
		otherPort["wg"] += 1
		withoutWg := maps.Clone(ports)
		delete(withoutWg, "wg")
		refuse("no listed host has the block", hosts{testProxyServingHost: {hostBlock.block + "x": ports}})
		refuse("the listed hosts have different ports", hosts{
			testProxyServingHost: {hostBlock.block: ports},
			"proxy-c.local.test": {hostBlock.block: otherPort},
		})
		refuse("a listed host without a WireGuard port", hosts{hostBlock.host: {hostBlock.block: withoutWg}})
		func() {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, proxyWgSecretCapabilityKey(hostBlock.host, hostBlock.block)).Err())
			})
			defer AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
			// the word of the host that is listed is not the word of this one
			AnnounceProxyWgSecretCapability(ctx, testProxyServingHost, hostBlock.block, time.Hour)
			refuse("a host that is gone", hosts{testProxyServingHost: {hostBlock.block: ports}})
		}()

		defer setTestProxyHosts(hosts{
			testProxyServingHost: {hostBlock.block: ports},
			"proxy-c.local.test": {hostBlock.block: maps.Clone(ports)},
		})()
		made, err := CreateProxyWgConfig(args, userSession, DefaultProxyWgSettings())
		if err != nil || made.Error != nil || made.WgConfig == nil || made.WgConfig.WgProxyPort != ports["wg"] {
			t.Fatalf("with a second host that has the block's ports: %v %+v", err, made.Error)
		}
	})
}

// Root cause: a new config of a serving host left its aliases' tunnel addresses
// alone, but a new config of an alias, or of a host that another one may serve
// later, took the first address free on its own host. The serving host holds all
// of them in one peer table keyed by tunnel address and keeps its own client
// there, so the new config would never connect.
func TestCreateProxyWgConfigLeavesOtherHostsAddressesAlone(t *testing.T) {
	for _, c := range []struct {
		name       string
		hostListed bool
		aliasEntry bool
	}{
		{name: "an alias that is listed", hostListed: true, aliasEntry: true},
		{name: "an alias that is not listed", aliasEntry: true},
		{name: "a host that is not listed and is no alias yet"},
	} {
		t.Run(c.name, func(t *testing.T) {
			runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
				ctx := context.Background()
				defer Testing_LiftProxyClientLimits()()
				setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 4)
				AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
				AnnounceProxyWgSecretCapability(ctx, testProxyServingHost, hostBlock.block, time.Hour)
				_, userSession := authClientTestNetwork(ctx, "test")
				ports := LoadServerProxyConfig().Hosts[hostBlock.host][hostBlock.block]
				type hosts = map[string]map[string]map[string]int

				// the proxy has the pool's first address on its own host
				created := createTestWgProxy(t, userSession, true)
				// the other host's proxies have the first two on theirs
				used := map[string]bool{}
				func() {
					defer setTestProxyHosts(hosts{testProxyServingHost: {hostBlock.block: ports}})()
					for range 2 {
						other := createTestWgProxy(t, userSession, true)
						if other.Error != nil || other.ProxyConfigResult.ProxyHost != testProxyServingHost {
							t.Fatalf("the other host's proxy: %+v", other.Error)
						}
						used[other.ProxyConfigResult.WgConfig.ClientIpv4.String()] = true
					}
				}()
				if len(used) != 2 || !used[created.ProxyConfigResult.WgConfig.ClientIpv4.String()] {
					t.Fatal("the hosts' addresses were not drawn in the pool's order")
				}

				listed := hosts{testProxyServingHost: {hostBlock.block: ports}}
				if c.hostListed {
					listed[hostBlock.host] = map[string]map[string]int{hostBlock.block: ports}
				}
				defer setTestProxyHosts(listed)()
				if c.aliasEntry {
					defer server.Vault.PushSimpleResource(ProxySizingResourceName, []byte(fmt.Sprintf(
						"alias_hosts:\n  %s:\n    - %s\n",
						testProxyServingHost,
						hostBlock.host,
					)))()
				}
				made, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *created.ClientId}, userSession, DefaultProxyWgSettings())
				if err != nil || made.Error != nil || made.WgConfig == nil {
					t.Fatalf("the new config was refused: %v %+v", err, made.Error)
				}
				if used[made.WgConfig.ClientIpv4.String()] {
					t.Fatalf("the new config has an address that a proxy of %s has in the block", testProxyServingHost)
				}
			})
		})
	}
}

// As the WireGuard configs: an OpenVPN proxy keeps its port in the list and gets
// new profiles when its host is not listed, while the host gives its word and
// the block's port is known.
func TestCreateProxyOpenVpnProfileOnAHostThatIsNotListed(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		if created.Error != nil {
			t.Fatalf("create: %+v", created.Error)
		}
		host, block := created.ProxyConfigResult.ProxyHost, created.ProxyConfigResult.Block
		ports := LoadServerProxyConfig().Hosts[host][block]
		args := &ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}

		type hosts = map[string]map[string]map[string]int
		refuse := func(what string, listed hosts) {
			t.Helper()
			defer setTestProxyHosts(listed)()
			result, err := CreateProxyOpenVpnProfile(args, userSession, DefaultProxyOpenVpnSettings())
			if err != nil || result.OpenVpnProfile != nil || result.Error == nil || !result.Error.Unavailable {
				t.Fatalf("%s: %v %+v", what, err, result.Error)
			}
		}
		otherPort := maps.Clone(ports)
		otherPort[ProxyOpenVpnService] += 1
		refuse("the listed hosts have different ports", hosts{
			testProxyServingHost: {block: ports},
			"proxy-c.local.test": {block: otherPort},
		})
		func() {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, proxyOpenVpnCapabilityKey(host, block)).Err())
			})
			defer Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
			refuse("a host that is gone", hosts{testProxyServingHost: {block: ports}})
		}()

		defer setTestProxyHosts(hosts{testProxyServingHost: {block: ports}})()
		listed, _ := testListedWgProxy(t, userSession, *created.ClientId)
		if len(listed.OpenVpnProfiles) != 1 {
			t.Fatalf("listed %d profiles, want 1", len(listed.OpenVpnProfiles))
		}
		if port := listed.OpenVpnProfiles[0].Port; port != testOpenVpnPort {
			t.Errorf("the list shows port %d, want %d", port, testOpenVpnPort)
		}
		made, err := CreateProxyOpenVpnProfile(args, userSession, DefaultProxyOpenVpnSettings())
		if err != nil || made.Error != nil || made.OpenVpnProfile == nil {
			t.Fatalf("the new profile was refused: %v %+v", err, made.Error)
		}
		if remote := fmt.Sprintf("remote %s %d\n", host, testOpenVpnPort); made.OpenVpnProfile.Port != testOpenVpnPort ||
			made.OpenVpnProfile.Transport != proxy.OpenVpnTransportUdp || !strings.Contains(made.OpenVpnProfile.Ovpn, remote) {
			t.Fatalf("the new profile has port %d and does not have the line %q", made.OpenVpnProfile.Port, remote)
		}
	})
}
