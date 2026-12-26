package model

// The WireGuard proxies of a host that proxy.yml no longer lists, against the
// database. The list says where new proxies go. The host's proxies stay, the
// host or the one that serves its clients goes on giving its word, and they get
// new configs as before.

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Lists other proxy hosts until restore, with the signing secrets and the
// WireGuard key as they are.
func setTestProxyHosts(hosts map[string]map[string]map[string]int) (restore func()) {
	loadServerProxyConfig := LoadServerProxyConfig
	serverProxyConfig := loadServerProxyConfig()
	serverProxyConfig.Hosts = hosts
	LoadServerProxyConfig = func() ServerProxyConfig { return serverProxyConfig }
	return func() {
		LoadServerProxyConfig = loadServerProxyConfig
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
