package model

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// proxyConfig with only the hosts, by name, that keep allows.
func testServerProxyConfigWithHosts(proxyConfig ServerProxyConfig, keep func(proxyHost string) bool) ServerProxyConfig {
	proxyConfig.Hosts = maps.Clone(proxyConfig.Hosts)
	maps.DeleteFunc(proxyConfig.Hosts, func(proxyHost string, _ map[string]map[string]int) bool {
		return !keep(proxyHost)
	})
	return proxyConfig
}

// The process read started, and proxy.yml is now. Undone when the test ends.
func setTestServerProxyConfigs(t testing.TB, started ServerProxyConfig, now ServerProxyConfig) {
	t.Helper()
	nowBytes, err := yaml.Marshal(&now)
	if err != nil {
		t.Fatal(err)
	}
	loadServerProxyConfig, readAgain := LoadServerProxyConfig, serverProxyConfigReadAgain
	pop := server.Vault.PushSimpleResource("proxy.yml", nowBytes)
	LoadServerProxyConfig = func() ServerProxyConfig { return started }
	serverProxyConfigReadAgain = &serverProxyConfigAgain{}
	t.Cleanup(func() {
		LoadServerProxyConfig, serverProxyConfigReadAgain = loadServerProxyConfig, readAgain
		pop()
	})
}

func testServerProxyConfigHosts(ports map[string]int) (hosts map[string]map[string]map[string]int) {
	hosts = map[string]map[string]map[string]int{}
	for proxyHost, port := range ports {
		hosts[proxyHost] = map[string]map[string]int{"g1": {"wg": port}}
	}
	return
}

// A host that joined after the process started answers with its own ports and
// key, and takes no new proxy from this process. proxy.yml is read again at
// most once a minute, for hosts that neither file has too.
func TestServerProxyConfigOfAHostThatJoinedLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"old": 1001}), Wg: ServerProxyConfigWg{PublicKey: "started"}}
		joined := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"old": 2001, "new": 2002}), Wg: ServerProxyConfigWg{PublicKey: "joined"}}
		setTestServerProxyConfigs(t, started, joined)
		require := func(proxyHost string, wantPort int, wantKey string) {
			t.Helper()
			proxyConfig, servicePorts := serverProxyConfigOfHost(proxyHost, "g1")
			if servicePorts["wg"] != wantPort || proxyConfig.Wg.PublicKey != wantKey {
				t.Fatalf("%s: port %d, key %q; want %d, %q", proxyHost, servicePorts["wg"], proxyConfig.Wg.PublicKey, wantPort, wantKey)
			}
		}

		// what the process started with stands for the hosts it has
		require("old", 1001, "started")
		require("new", 2002, "joined")
		// the hosts have different ports, so nothing tells this one's
		require("gone", 0, "joined")
		if _, ok := LoadServerProxyConfig().Hosts["new"]; ok {
			t.Fatal("the process creates proxies on a host that joined after it started")
		}

		// a third host is seen a minute after the last read, not before
		third, err := yaml.Marshal(&ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"new": 3002, "third": 3003}), Wg: ServerProxyConfigWg{PublicKey: "third"}})
		if err != nil {
			t.Fatal(err)
		}
		defer server.Vault.PushSimpleResource("proxy.yml", third)()
		time.Sleep(serverProxyHostsReadInterval - time.Millisecond)
		require("third", 0, "joined")
		require("new", 2002, "joined")
		time.Sleep(time.Millisecond)
		require("third", 3003, "third")
		require("new", 3002, "third")
	})
}

// A host that takes no new proxies is in neither file. Its ports are those its
// block has on the hosts of proxy.yml as it is now, not on those the process
// started with, and it takes no new proxy.
func TestServerProxyConfigOfAHostThatTakesNoNewProxies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"old": 1001}), Wg: ServerProxyConfigWg{PublicKey: "started"}}
		now := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"old": 2001, "new": 2001}), Wg: ServerProxyConfigWg{PublicKey: "now"}}
		setTestServerProxyConfigs(t, started, now)
		proxyConfig, servicePorts := serverProxyConfigOfHost("left", "g1")
		if servicePorts["wg"] != 2001 || proxyConfig.Wg.PublicKey != "now" {
			t.Fatalf("port %d, key %q; want the block's port 2001 with the key of now", servicePorts["wg"], proxyConfig.Wg.PublicKey)
		}
		if _, servicePorts := serverProxyConfigOfHost("left", "g2"); len(servicePorts) != 0 {
			t.Fatalf("a block that no host has: ports %v", servicePorts)
		}
		for _, proxyConfig := range []ServerProxyConfig{proxyConfig, LoadServerProxyConfig()} {
			if _, ok := proxyConfig.Hosts["left"]; ok {
				t.Fatal("the host takes new proxies")
			}
		}
	})
}

// While proxy.yml can't be read, the hosts the process started with answer.
func TestServerProxyConfigReadAgainThatNeverWorkedKeepsTheFirstHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"old": 1001}), Wg: ServerProxyConfigWg{PublicKey: "started"}}
		setTestServerProxyConfigs(t, started, started)
		readConfig := readServerProxyConfig
		readServerProxyConfig = func() (ServerProxyConfig, error) {
			return ServerProxyConfig{}, errors.New("synthetic read failure")
		}
		defer func() { readServerProxyConfig = readConfig }()
		proxyConfig, servicePorts := serverProxyConfigOfHost("left", "g1")
		if servicePorts["wg"] != 1001 || proxyConfig.Wg.PublicKey != "started" {
			t.Fatalf("port %d, key %q; want 1001 with the first key", servicePorts["wg"], proxyConfig.Wg.PublicKey)
		}
	})
}

// A proxy.yml that does not parse leaves the hosts of the last read standing,
// and is not read by every request.
func TestServerProxyConfigReadAgainThatFailsKeepsTheHosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		joined := ServerProxyConfig{Hosts: testServerProxyConfigHosts(map[string]int{"new": 2002})}
		setTestServerProxyConfigs(t, ServerProxyConfig{}, joined)
		reads := 0
		var failure error
		readConfig := readServerProxyConfig
		readServerProxyConfig = func() (ServerProxyConfig, error) {
			reads += 1
			if failure != nil {
				return ServerProxyConfig{}, failure
			}
			return readConfig()
		}
		defer func() { readServerProxyConfig = readConfig }()

		if _, servicePorts := serverProxyConfigOfHost("new", "g1"); servicePorts["wg"] != 2002 {
			t.Fatal("the host that joined is not known")
		}
		failure = errors.New("synthetic read failure")
		time.Sleep(serverProxyHostsReadInterval)
		for range 5 {
			if _, servicePorts := serverProxyConfigOfHost("new", "g1"); servicePorts["wg"] != 2002 {
				t.Fatal("a read that failed dropped the hosts")
			}
		}
		connect.AssertEqual(t, reads, 2)
	})
}

// The error of a proxy.yml that does not decode names the lines and holds
// nothing of the file. The decoder quotes the first 7 characters of a value of
// another type, so the values start with a word that is no longer than that.
func TestServerProxyConfigThatDoesNotDecodeIsNotQuoted(t *testing.T) {
	broken := "secrets: Zqxjk-signing-secret\nwg:\n  private_key: [Zqxjk-private-key]\nhosts: Zqxjk-host\n"
	// the case is worth its name only while the decoder does quote the file
	decodeErr := yaml.Unmarshal([]byte(broken), &ServerProxyConfig{})
	if decodeErr == nil || !strings.Contains(decodeErr.Error(), "Zqxjk") {
		t.Fatalf("the decoder's own error quotes nothing: %v", decodeErr)
	}
	defer server.Vault.PushSimpleResource("proxy.yml", []byte(broken))()
	_, readErr := readServerProxyConfig()
	_, startErr := decodeServerProxyConfig([]byte(broken))
	for _, err := range []error{readErr, startErr} {
		if err == nil || err.Error() != "proxy.yml: lines 1, 3, 4 do not decode" {
			t.Errorf("a proxy.yml that does not decode: %v", err)
		}
	}
}

// A WireGuard proxy on a host that joined after this process started: the list
// shows its port, and a new config is made with the host's port. Once proxy.yml
// has neither the host nor another one with its block, the list's port is 0, and
// a new config is refused.
func TestProxyWgConfigOnAHostThatJoinedLater(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		proxyResult := createTestWgProxy(t, userSession, true)
		if proxyResult.Error != nil {
			t.Fatalf("the create answered %+v", proxyResult.Error)
		}
		proxyClient := proxyResult.ProxyConfigResult.ProxyClient
		port := proxyResult.ProxyConfigResult.WgConfig.WgProxyPort
		if port == 0 {
			t.Fatal("the config has no port")
		}
		joined := LoadServerProxyConfig()
		started := testServerProxyConfigWithHosts(joined, func(proxyHost string) bool { return proxyHost != proxyClient.ProxyHost })

		setTestServerProxyConfigs(t, started, joined)
		listed, _ := testListedWgProxy(t, userSession, *proxyResult.ClientId)
		if listed.WgConfig == nil || listed.WgConfig.WgProxyPort != port {
			t.Errorf("the list shows %+v, want port %d", listed.WgConfig, port)
		}
		result, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *proxyResult.ClientId}, userSession, DefaultProxyWgSettings())
		if err != nil || result.Error != nil || result.WgConfig == nil || result.WgConfig.WgProxyPort != port {
			t.Errorf("a new config: %v %+v", err, result)
		}

		setTestServerProxyConfigs(t, started, started)
		listed, listJson := testListedWgProxy(t, userSession, *proxyResult.ClientId)
		if listed.WgConfig == nil || !strings.Contains(listJson, `"wg_proxy_port":0,`) {
			t.Errorf("the list of a proxy whose host is gone: %s", listJson)
		}
		result, err = CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *proxyResult.ClientId}, userSession, DefaultProxyWgSettings())
		if err != nil || result.Error == nil || !result.Error.Unavailable {
			t.Errorf("a new config on a host that is gone: %v %+v", err, result)
		}
	})
}

// As TestProxyWgConfigOnAHostThatJoinedLater, for an OpenVPN proxy.
func TestProxyOpenVpnProfileOnAHostThatJoinedLater(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		settings := DefaultProxyOpenVpnSettings()
		proxyResult := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		if proxyResult.Error != nil {
			t.Fatalf("the create answered %+v", proxyResult.Error)
		}
		proxyHost := proxyResult.ProxyConfigResult.ProxyHost
		joined := LoadServerProxyConfig()
		started := testServerProxyConfigWithHosts(joined, func(host string) bool { return host != proxyHost })

		setTestServerProxyConfigs(t, started, joined)
		listed, _ := testListedWgProxy(t, userSession, *proxyResult.ClientId)
		if len(listed.OpenVpnProfiles) != 1 || listed.OpenVpnProfiles[0].Port != testOpenVpnPort {
			t.Errorf("the list shows %+v, want one profile at port %d", listed.OpenVpnProfiles, testOpenVpnPort)
		}
		made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *proxyResult.ClientId}, userSession, settings)
		if err != nil || made.Error != nil || made.OpenVpnProfile == nil || made.OpenVpnProfile.Port != testOpenVpnPort {
			t.Errorf("a new profile: %v %+v", err, made)
		}

		setTestServerProxyConfigs(t, started, started)
		listed, listJson := testListedWgProxy(t, userSession, *proxyResult.ClientId)
		if len(listed.OpenVpnProfiles) == 0 || strings.Contains(listJson, `"port":11194`) || !strings.Contains(listJson, `"port":0`) {
			t.Errorf("the list of a proxy whose host is gone: %s", listJson)
		}
		made, err = CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *proxyResult.ClientId}, userSession, settings)
		if err != nil || made.Error == nil || !made.Error.Unavailable {
			t.Errorf("a new profile on a host that is gone: %v %+v", err, made)
		}
	})
}
