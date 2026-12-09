package model

// The WireGuard configs with a shared secret, against the database: a create
// that asks for one, a new config of a proxy that exists, what is stored and
// listed, what a proxy host reads, and every refusal.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Identifies the single WireGuard host block supplied by a test fixture.
type testProxyWgHostBlock struct {
	host  string
	block string
}

// Requires one of the known synthetic fixture blocks before the test runs.
func requireTestProxyWgHostBlock(t testing.TB, hosts map[string]map[string]map[string]int) testProxyWgHostBlock {
	t.Helper()
	if len(hosts) == 1 {
		for _, fixture := range []testProxyWgHostBlock{
			{host: "proxy.local.test", block: "test"},
			{host: "proxy.fixture.example", block: "fixture"},
		} {
			if blocks := hosts[fixture.host]; len(blocks) == 1 && 0 < blocks[fixture.block]["wg"] {
				return fixture
			}
		}
	}
	t.Fatal("expected one configured synthetic WireGuard fixture block")
	return testProxyWgHostBlock{}
}

// A host block that says it can set secrets, and an address pool.
func setTestProxyWgHost(t testing.TB, ctx context.Context, hostBlock testProxyWgHostBlock) {
	t.Helper()
	setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 64)
	AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
}

// Runs the test once against a database of its own, with every plan allowed
// WireGuard.
func runTestProxyWg(t *testing.T, callback func(t testing.TB, hostBlock testProxyWgHostBlock)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetEnforceFeatures(false)()
		hostBlock := requireTestProxyWgHostBlock(t, LoadServerProxyConfig().Hosts)
		callback(t, hostBlock)
	})
}

// Creates a WireGuard proxy on the network.
func createTestWgProxy(t testing.TB, userSession *session.ClientSession, presharedKey bool) *AuthNetworkClientResult {
	t.Helper()
	result, err := AuthNetworkClient(
		&AuthNetworkClientArgs{
			Description: "proxy",
			DeviceSpec:  "ur.io proxy wireguard",
			ProxyConfig: &ProxyConfig{
				EnableWg:       true,
				WgPresharedKey: presharedKey,
				InitialDeviceState: &ExtendedProxyDeviceState{
					ProxyDeviceState: ProxyDeviceState{Location: authClientTestBestAvailableLocation()},
				},
			},
		},
		userSession,
	)
	if err != nil {
		t.Fatalf("create: %s", err)
	}
	return result
}

// The rows of a proxy as stored, the current one first.
type testProxyWgRow struct {
	clientPublicKey string
	clientIpv4      int64
	sealed          *string
	expireTime      *time.Time
}

func testProxyWgRows(ctx context.Context, proxyId server.Id) (rows []testProxyWgRow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT client_public_key, client_ipv4, preshared_key_sealed, expire_time
			FROM proxy_client_wg_peer
			WHERE proxy_id = $1
			ORDER BY expire_time DESC NULLS FIRST
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row testProxyWgRow
				server.Raise(result.Scan(&row.clientPublicKey, &row.clientIpv4, &row.sealed, &row.expireTime))
				rows = append(rows, row)
			}
		})
	})
	return
}

// The proxy_client row as stored.
func testProxyClientRow(ctx context.Context, proxyId server.Id) (clientIpv4 *int64, clientPublicKey *string, proxyClientJson string) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT client_ipv4, client_public_key, proxy_client_json FROM proxy_client WHERE proxy_id = $1`,
			proxyId,
		).Scan(&clientIpv4, &clientPublicKey, &proxyClientJson))
	})
	return
}

// What the proxy host reads of the proxy, by the full read and by the read of
// its last change, which must agree.
func testProxyWgHostPeers(t testing.TB, ctx context.Context, hostBlock testProxyWgHostBlock, proxyId server.Id, now time.Time) []*ProxyWgPeer {
	t.Helper()
	all, maxChangeId, err := GetProxyClientsSince(ctx, hostBlock.host, hostBlock.block, 0)
	if err != nil {
		t.Fatal(err)
	}
	if all[proxyId] == nil {
		t.Fatal("the full read lacks the proxy")
	}
	peers := all[proxyId].HostWgPeers(now)
	one, err := GetProxyClient(ctx, proxyId)
	if err != nil {
		t.Fatal(err)
	}
	active, err := GetActiveProxyWgClients(ctx, hostBlock.host, hostBlock.block)
	if err != nil || active[proxyId] == nil {
		t.Fatalf("the alias read lacks the proxy (%v)", err)
	}
	reads := map[string][]*ProxyWgPeer{
		"one proxy": one.HostWgPeers(now),
		"alias":     active[proxyId].HostWgPeers(now),
	}
	// the changes since the last one, when it is this proxy's
	if since, _, err := GetProxyClientsSince(ctx, hostBlock.host, hostBlock.block, maxChangeId); err != nil {
		t.Fatal(err)
	} else if since[proxyId] != nil {
		reads["last change"] = since[proxyId].HostWgPeers(now)
	}
	encode := func(peers []*ProxyWgPeer) string {
		lines := []string{}
		for _, peer := range peers {
			lines = append(lines, fmt.Sprintf("%s %s %t %s %v", peer.ClientPublicKey, peer.ClientIpv4, peer.Preshared, peer.PresharedKey.Reveal(), peer.ExpireTime))
		}
		return strings.Join(lines, "\n")
	}
	for name, read := range reads {
		if encode(read) != encode(peers) {
			t.Fatalf("the %s read differs from the full read:\n%s\nwant\n%s", name, encode(read), encode(peers))
		}
	}
	return peers
}

// The proxy in the network's proxies list.
func testListedWgProxy(t testing.TB, userSession *session.ClientSession, clientId server.Id) (*ProxyClient, string) {
	t.Helper()
	result, err := GetNetworkProxies(userSession)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range result.Clients {
		if client.ClientId == clientId {
			return client.ProxyClient, string(encoded)
		}
	}
	t.Fatal("the proxy is not in the list")
	return nil, ""
}

func requireNoTestSecrets(t testing.TB, what string, text string, wgConfigs ...*WgConfig) {
	t.Helper()
	for _, wgConfig := range wgConfigs {
		for name, hidden := range map[string]string{
			"secret":      wgConfig.PresharedKey.Reveal(),
			"private key": wgConfig.ClientPrivateKey,
		} {
			if hidden != "" && strings.Contains(text, hidden) {
				t.Fatalf("%s holds the %s", what, name)
			}
		}
	}
	if strings.Contains(text, "PresharedKey = ") {
		t.Fatalf("%s holds a PresharedKey line", what)
	}
}

// A create that asks for a secret answers with it once. Stored are the public
// key, the address and the sealed secret; the json and the list hold neither the
// secret, the private key nor the config; the host reads the secret and no
// older host sees a peer. A create that does not ask is what it was.
func TestCreateProxyClientWithPresharedKey(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")

		result := createTestWgProxy(t, userSession, true)
		if result.Error != nil || result.ProxyConfigResult == nil || result.ProxyConfigResult.WgConfig == nil {
			t.Fatalf("the create answered %+v", result.Error)
		}
		proxyId := result.ProxyConfigResult.ProxyId
		wgConfig := result.ProxyConfigResult.WgConfig
		if wgConfig.PresharedKey == "" || !wgConfig.HasPresharedKey ||
			strings.Count(wgConfig.Config, "PresharedKey = "+wgConfig.PresharedKey.Reveal()+"\n") != 1 ||
			!strings.Contains(wgConfig.Config, "PrivateKey = "+wgConfig.ClientPrivateKey+"\n") {
			t.Fatal("the answer lacks the config or its secret")
		}

		clientIpv4, clientPublicKey, proxyClientJson := testProxyClientRow(ctx, proxyId)
		if clientIpv4 == nil || *clientIpv4 != Ipv4ToInt(wgConfig.ClientIpv4) || clientPublicKey == nil || *clientPublicKey != wgConfig.ClientPublicKey {
			t.Fatal("the proxy's row does not hold its peer's address and key")
		}
		requireNoTestSecrets(t, "the stored json", proxyClientJson, wgConfig)
		// what a host of an older release reads: no peer to add
		var oldHostView struct {
			WgConfig *struct{} `json:"wg_config"`
		}
		if err := json.Unmarshal([]byte(proxyClientJson), &oldHostView); err != nil || oldHostView.WgConfig != nil {
			t.Fatalf("an older host would add the peer without its secret (%v)", err)
		}
		rows := testProxyWgRows(ctx, proxyId)
		if len(rows) != 1 || rows[0].clientPublicKey != wgConfig.ClientPublicKey || rows[0].sealed == nil || rows[0].expireTime != nil {
			t.Fatalf("rows = %+v", rows)
		}
		requireNoTestSecrets(t, "the row", *rows[0].sealed, wgConfig)

		peers := testProxyWgHostPeers(t, ctx, hostBlock, proxyId, server.NowUtc())
		if len(peers) != 1 || peers[0].PresharedKey != wgConfig.PresharedKey || peers[0].ClientPublicKey != wgConfig.ClientPublicKey ||
			peers[0].ClientIpv4 != wgConfig.ClientIpv4 || peers[0].ProxyPublicKey != wgConfig.ProxyPublicKey {
			t.Fatalf("the host reads %v", peers)
		}

		listed, listJson := testListedWgProxy(t, userSession, *result.ClientId)
		requireNoTestSecrets(t, "the list", listJson, wgConfig)
		if listed.WgConfig == nil || !listed.WgConfig.HasPresharedKey || listed.WgConfig.Config != "" || listed.WgConfig.ClientPrivateKey != "" ||
			listed.WgConfig.ClientPublicKey != wgConfig.ClientPublicKey || listed.WgConfig.ClientIpv4 != wgConfig.ClientIpv4 ||
			listed.WgConfig.WgProxyPort != wgConfig.WgProxyPort || listed.WgConfig.PreviousExpireTime != nil {
			t.Fatalf("the list shows %v", listed.WgConfig)
		}
		if networkClient := GetNetworkClient(ctx, *result.ClientId); networkClient == nil || networkClient.ProxyClient == nil || networkClient.ProxyClient.WgConfig != nil {
			t.Fatal("the client read shows the config")
		}

		// a create that does not ask: the config of before, stored and listed
		plain := createTestWgProxy(t, userSession, false)
		plainConfig := plain.ProxyConfigResult.WgConfig
		if plainConfig == nil || plainConfig.HasPresharedKey || plainConfig.PresharedKey != "" || strings.Contains(plainConfig.Config, "PresharedKey") {
			t.Fatal("a create that did not ask got a secret")
		}
		if len(testProxyWgRows(ctx, plain.ProxyConfigResult.ProxyId)) != 0 {
			t.Fatal("a create that did not ask has a row")
		}
		listed, listJson = testListedWgProxy(t, userSession, *plain.ClientId)
		if listed.WgConfig == nil || listed.WgConfig.Config != plainConfig.Config || listed.WgConfig.HasPresharedKey {
			t.Fatal("the config without a secret is no longer listed")
		}
		requireNoTestSecrets(t, "the list", listJson, wgConfig)
		peers = testProxyWgHostPeers(t, ctx, hostBlock, plain.ProxyConfigResult.ProxyId, server.NowUtc())
		if len(peers) != 1 || peers[0].Preshared || peers[0].ClientPublicKey != plainConfig.ClientPublicKey {
			t.Fatalf("the host reads %v for a proxy without a secret", peers)
		}
	})
}

// A create that needs a secret which cannot be set is refused and creates
// nothing: with secrets off, with no block that says it sets them, and with one
// that holds other keys. A create that does not need one goes on.
func TestCreateProxyClientWithPresharedKeyRefusesWithoutAHost(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 64)
		_, userSession := authClientTestNetwork(ctx, "test")

		requireRefused := func(what string) {
			t.Helper()
			before := authClientTestWritesNow(ctx)
			result := createTestWgProxy(t, userSession, true)
			if result.Error == nil || !result.Error.WgPresharedKeyUnavailable || result.ClientId != nil || result.ProxyConfigResult != nil {
				t.Fatalf("%s: answered %+v", what, result)
			}
			if after := authClientTestWritesNow(ctx); after != before {
				t.Fatalf("%s: the refusal wrote %+v, was %+v", what, after, before)
			}
			if plain := createTestWgProxy(t, userSession, false); plain.Error != nil || plain.ProxyConfigResult.WgConfig == nil || plain.ProxyConfigResult.WgConfig.HasPresharedKey {
				t.Fatalf("%s: a create without a secret answered %+v", what, plain.Error)
			}
		}

		requireRefused("no block says it sets secrets")

		// another block's word is not this one's
		AnnounceProxyWgSecretCapability(ctx, hostBlock.host, "other", time.Hour)
		requireRefused("only another block says so")

		// a block that holds other sealing keys could not open the secret
		func() {
			previous := proxyWgSecretKeys
			proxyWgSecretKeys = func() ([][]byte, error) { return [][]byte{slices.Repeat([]byte{7}, 32)}, nil }
			defer func() { proxyWgSecretKeys = previous }()
			AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
		}()
		requireRefused("the block holds other keys")

		AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
		func() {
			defer server.Config.PushSimpleResource("proxy.yml", []byte("wg_preshared_key: 'off'\n"))()
			requireRefused("secrets are off")
		}()

		if result := createTestWgProxy(t, userSession, true); result.Error != nil || !result.ProxyConfigResult.WgConfig.HasPresharedKey {
			t.Fatalf("the create with a capable host answered %+v", result.Error)
		}

		// always: a create that does not ask gets one too, or is refused
		defer server.Config.PushSimpleResource("proxy.yml", []byte("wg_preshared_key: always\n"))()
		if result := createTestWgProxy(t, userSession, false); result.Error != nil || !result.ProxyConfigResult.WgConfig.HasPresharedKey {
			t.Fatalf("always: answered %+v", result.Error)
		}
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, proxyWgSecretCapabilityKey(hostBlock.host, hostBlock.block)).Err())
		})
		if result := createTestWgProxy(t, userSession, false); result.Error == nil || !result.Error.WgPresharedKeyUnavailable {
			t.Fatal("always: a create went on without the secret")
		}
	})
}

// A new config for a proxy that had one without a secret: new keys, a new
// address and a secret. The old peer works for 30 days, unchanged and without a
// secret, next to the new one, and then not; an older host keeps serving it. The
// next new config ends it at once and gives the one between its 30 days.
func TestCreateProxyWgConfigReplacesAConfig(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		settings := DefaultProxyWgSettings()
		settings.NewConfigMinInterval = time.Second

		plain := createTestWgProxy(t, userSession, false)
		proxyId := plain.ProxyConfigResult.ProxyId
		oldConfig := plain.ProxyConfigResult.WgConfig
		args := &ProxyWgConfigArgs{ClientId: *plain.ClientId}

		now := server.NowUtc().Truncate(time.Second)
		defer Testing_SetProxyWgConfigNow(func() time.Time { return now })()

		first, err := CreateProxyWgConfig(args, userSession, settings)
		if err != nil || first.Error != nil || first.WgConfig == nil {
			t.Fatalf("the new config: %v %+v", err, first)
		}
		firstConfig := first.WgConfig
		if !firstConfig.HasPresharedKey || firstConfig.PresharedKey == "" || !strings.Contains(firstConfig.Config, "PresharedKey = "+firstConfig.PresharedKey.Reveal()) {
			t.Fatal("the new config has no secret")
		}
		if firstConfig.ClientPublicKey == oldConfig.ClientPublicKey || firstConfig.ClientPrivateKey == oldConfig.ClientPrivateKey || firstConfig.ClientIpv4 == oldConfig.ClientIpv4 {
			t.Fatal("the new config reuses the old keys or address")
		}
		if first.PreviousExpireTime == nil || !first.PreviousExpireTime.Equal(now.Add(30*24*time.Hour)) {
			t.Fatalf("the old config stops at %v", first.PreviousExpireTime)
		}

		peers := testProxyWgHostPeers(t, ctx, hostBlock, proxyId, now)
		if len(peers) != 2 || peers[0].ClientPublicKey != firstConfig.ClientPublicKey || peers[0].PresharedKey != firstConfig.PresharedKey ||
			peers[1].ClientPublicKey != oldConfig.ClientPublicKey || peers[1].ClientIpv4 != oldConfig.ClientIpv4 || peers[1].Preshared {
			t.Fatalf("the host reads %v", peers)
		}
		if peers := testProxyWgHostPeers(t, ctx, hostBlock, proxyId, now.Add(30*24*time.Hour-time.Second)); len(peers) != 2 {
			t.Fatal("the old peer ended before its 30 days")
		}
		if peers := testProxyWgHostPeers(t, ctx, hostBlock, proxyId, now.Add(30*24*time.Hour)); len(peers) != 1 || peers[0].ClientPublicKey != firstConfig.ClientPublicKey {
			t.Fatal("the old peer outlived its 30 days")
		}
		// an older host still serves the old config from the json
		clientIpv4, _, proxyClientJson := testProxyClientRow(ctx, proxyId)
		if *clientIpv4 != Ipv4ToInt(firstConfig.ClientIpv4) {
			t.Fatal("the proxy's row does not hold the new address")
		}
		requireNoTestSecrets(t, "the stored json", strings.ReplaceAll(proxyClientJson, oldConfig.ClientPrivateKey, ""), firstConfig)
		stored, err := parseProxyClientJson(proxyClientJson)
		if err != nil || stored.WgConfig == nil || stored.WgConfig.ClientPublicKey != oldConfig.ClientPublicKey {
			t.Fatal("the json lost the old config")
		}
		// the list shows the new config's public parts only, and when the old
		// one stops; the old private key is out of it too
		listed, listJson := testListedWgProxy(t, userSession, *plain.ClientId)
		requireNoTestSecrets(t, "the list", listJson, firstConfig, oldConfig)
		if listed.WgConfig == nil || !listed.WgConfig.HasPresharedKey || listed.WgConfig.ClientPublicKey != firstConfig.ClientPublicKey ||
			listed.WgConfig.PreviousExpireTime == nil || !listed.WgConfig.PreviousExpireTime.Equal(*first.PreviousExpireTime) {
			t.Fatalf("the list shows %v", listed.WgConfig)
		}

		// the second new config
		now = now.Add(2 * time.Hour)
		second, err := CreateProxyWgConfig(args, userSession, settings)
		if err != nil || second.Error != nil {
			t.Fatalf("the second new config: %v %+v", err, second)
		}
		peers = testProxyWgHostPeers(t, ctx, hostBlock, proxyId, now)
		if len(peers) != 2 || peers[0].ClientPublicKey != second.WgConfig.ClientPublicKey || peers[1].ClientPublicKey != firstConfig.ClientPublicKey ||
			peers[1].PresharedKey != firstConfig.PresharedKey || !peers[1].ExpireTime.Equal(now.Add(30*24*time.Hour)) {
			t.Fatalf("the host reads %v", peers)
		}
		_, _, proxyClientJson = testProxyClientRow(ctx, proxyId)
		requireNoTestSecrets(t, "the stored json", proxyClientJson, oldConfig, firstConfig, second.WgConfig)

		// revoking ends the one in use at once
		now = now.Add(2 * time.Hour)
		third, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *plain.ClientId, RevokePrevious: true}, userSession, settings)
		if err != nil || third.Error != nil || third.PreviousExpireTime != nil {
			t.Fatalf("the revoking new config: %v %+v", err, third)
		}
		peers = testProxyWgHostPeers(t, ctx, hostBlock, proxyId, now)
		if len(peers) != 1 || peers[0].ClientPublicKey != third.WgConfig.ClientPublicKey {
			t.Fatalf("after a revoke the host reads %v", peers)
		}

		// every answer had its own keys and secret. An address that an ended
		// config gave back may be drawn again: its key no longer opens anything
		seen := map[string]bool{}
		for _, wgConfig := range []*WgConfig{oldConfig, firstConfig, second.WgConfig, third.WgConfig} {
			for _, value := range []string{wgConfig.ClientPublicKey, wgConfig.ClientPrivateKey, wgConfig.PresharedKey.Reveal()} {
				if value != "" && seen[value] {
					t.Fatal("two configs share a value")
				}
				seen[value] = true
			}
		}
	})
}

// Revoking a config from before the table leaves no peer of it, for this release
// and for a host of an older one.
func TestCreateProxyWgConfigRevokesAConfigWithoutASecret(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		plain := createTestWgProxy(t, userSession, false)
		result, err := CreateProxyWgConfig(
			&ProxyWgConfigArgs{ClientId: *plain.ClientId, RevokePrevious: true},
			userSession,
			DefaultProxyWgSettings(),
		)
		if err != nil || result.Error != nil {
			t.Fatalf("%v %+v", err, result)
		}
		peers := testProxyWgHostPeers(t, ctx, hostBlock, plain.ProxyConfigResult.ProxyId, server.NowUtc())
		if len(peers) != 1 || peers[0].ClientPublicKey != result.WgConfig.ClientPublicKey {
			t.Fatalf("the host reads %v", peers)
		}
		_, _, proxyClientJson := testProxyClientRow(ctx, plain.ProxyConfigResult.ProxyId)
		requireNoTestSecrets(t, "the stored json", proxyClientJson, plain.ProxyConfigResult.WgConfig, result.WgConfig)
	})
}

// Every refusal of a new config changes nothing: another network's proxy, a
// proxy without WireGuard, a removed one, a client token, secrets off, a host
// that cannot set one, and too many. A refusal does not spend the limit.
func TestCreateProxyWgConfigRefusals(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		_, otherSession := authClientTestNetwork(ctx, "other")
		settings := DefaultProxyWgSettings()

		wg := createTestWgProxy(t, userSession, true)
		proxyId := wg.ProxyConfigResult.ProxyId
		args := &ProxyWgConfigArgs{ClientId: *wg.ClientId}
		https, err := AuthNetworkClient(
			&AuthNetworkClientArgs{
				Description: "proxy",
				DeviceSpec:  "proxy",
				ProxyConfig: &ProxyConfig{
					InitialDeviceState: &ExtendedProxyDeviceState{
						ProxyDeviceState: ProxyDeviceState{Location: authClientTestBestAvailableLocation()},
					},
				},
			},
			userSession,
		)
		connect.AssertEqual(t, err, nil)

		before := testProxyWgRows(ctx, proxyId)
		refuse := func(what string, args *ProxyWgConfigArgs, clientSession *session.ClientSession, check func(*ProxyWgConfigError) bool) {
			t.Helper()
			result, err := CreateProxyWgConfig(args, clientSession, settings)
			if err != nil || result.WgConfig != nil || result.Error == nil || result.Error.Message == "" || !check(result.Error) {
				t.Fatalf("%s: %v %+v", what, err, result.Error)
			}
			if after := testProxyWgRows(ctx, proxyId); len(after) != len(before) || after[0].clientPublicKey != before[0].clientPublicKey {
				t.Fatalf("%s: the refusal changed the proxy", what)
			}
		}
		notFound := func(refusal *ProxyWgConfigError) bool {
			return !refusal.RateLimited && !refusal.Unavailable && !refusal.UpgradeRequired
		}
		unavailable := func(refusal *ProxyWgConfigError) bool { return refusal.Unavailable }

		refuse("another network", args, otherSession, notFound)
		refuse("a proxy without WireGuard", &ProxyWgConfigArgs{ClientId: *https.ClientId}, userSession, notFound)
		refuse("no proxy", &ProxyWgConfigArgs{ClientId: server.NewId()}, userSession, notFound)
		clientJwt := *userSession.ByJwt
		clientJwt.ClientId = wg.ClientId
		clientSession := *userSession
		clientSession.ByJwt = &clientJwt
		refuse("a client token", args, &clientSession, notFound)
		func() {
			defer server.Config.PushSimpleResource("proxy.yml", []byte("wg_preshared_key: 'off'\n"))()
			refuse("secrets are off", args, userSession, unavailable)
		}()
		func() {
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, proxyWgSecretCapabilityKey(hostBlock.host, hostBlock.block)).Err())
			})
			defer AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
			refuse("a host that cannot set secrets", args, userSession, unavailable)
		}()
		func() {
			loadServerProxyConfig := LoadServerProxyConfig
			LoadServerProxyConfig = func() ServerProxyConfig { return ServerProxyConfig{} }
			defer func() { LoadServerProxyConfig = loadServerProxyConfig }()
			refuse("a host that is gone", args, userSession, unavailable)
		}()

		func() {
			defer Testing_SetEnforceFeatures(true)()
			refuse("a plan without WireGuard", args, userSession, func(refusal *ProxyWgConfigError) bool { return refusal.UpgradeRequired })
		}()

		// none of it spent the minute
		made, err := CreateProxyWgConfig(args, userSession, settings)
		if err != nil || made.Error != nil {
			t.Fatalf("after the refusals: %v %+v", err, made.Error)
		}
		before = testProxyWgRows(ctx, proxyId)
		refuse("twice a minute", args, userSession, func(refusal *ProxyWgConfigError) bool { return refusal.RateLimited })

		_, err = RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: *wg.ClientId}, userSession)
		connect.AssertEqual(t, err, nil)
		refuse("a removed proxy", args, userSession, notFound)
	})
}

// A tunnel address in use by a replaced config is drawn for nobody else, and
// removing a proxy removes its rows and frees its addresses.
func TestProxyWgPeerAddressesAndCleanup(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		// four addresses: the proxy's two, and two others
		setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 4)
		AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
		_, userSession := authClientTestNetwork(ctx, "test")

		proxyResult := createTestWgProxy(t, userSession, false)
		proxyId := proxyResult.ProxyConfigResult.ProxyId
		newConfig, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *proxyResult.ClientId}, userSession, DefaultProxyWgSettings())
		if err != nil || newConfig.Error != nil {
			t.Fatalf("%v %+v", err, newConfig.Error)
		}
		used := map[string]bool{
			proxyResult.ProxyConfigResult.WgConfig.ClientIpv4.String(): true,
			newConfig.WgConfig.ClientIpv4.String():                     true,
		}
		for range 2 {
			address := createTestWgProxy(t, userSession, true).ProxyConfigResult.WgConfig.ClientIpv4.String()
			if used[address] {
				t.Fatalf("%s was drawn twice", address)
			}
			used[address] = true
		}
		if len(used) != 4 {
			t.Fatalf("%d addresses in use, want 4", len(used))
		}

		RemoveProxyDeviceConfig(ctx, proxyId)
		if rows := testProxyWgRows(ctx, proxyId); len(rows) != 0 {
			t.Fatalf("a removed proxy left %d rows", len(rows))
		}
		for range 2 {
			if result := createTestWgProxy(t, userSession, true); result.Error != nil {
				t.Fatalf("the freed addresses are not drawn again: %+v", result.Error)
			}
		}
	})
}

// Everything the process writes to stderr while f runs, at the most verbose log
// level.
func captureTestProxyWgStderr(t testing.TB, f func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	set := func(name string, value string) func() {
		previous := flag.Lookup(name).Value.String()
		if err := flag.Lookup(name).Value.Set(value); err != nil {
			t.Fatal(err)
		}
		return func() { _ = flag.Lookup(name).Value.Set(previous) }
	}
	defer set("logtostderr", "true")()
	defer set("v", "10")()
	previous := os.Stderr
	os.Stderr = file
	func() {
		defer func() { os.Stderr = previous }()
		f()
		glog.Flush()
	}()
	contents, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

// No secret and no private key is in the logs of a create, a new config, a
// refused one, a list or a host's read, at any log level, and neither is it in
// the json of an error.
func TestProxyWgSecretsAreNotLogged(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")
		wgConfigs := []*WgConfig{}
		captured := captureTestProxyWgStderr(t, func() {
			glog.Infof("[test]the capture sees lines\n")
			for _, presharedKey := range []bool{false, true} {
				created := createTestWgProxy(t, userSession, presharedKey)
				if created.Error != nil || created.ProxyConfigResult == nil || created.ProxyConfigResult.WgConfig == nil {
					t.Fatalf("no config was made: %+v", created.Error)
				}
				wgConfigs = append(wgConfigs, created.ProxyConfigResult.WgConfig)
				result, err := CreateProxyWgConfig(
					&ProxyWgConfigArgs{ClientId: *created.ClientId},
					userSession,
					DefaultProxyWgSettings(),
				)
				if err != nil || result.Error != nil {
					t.Fatalf("new config: %v %+v", err, result)
				}
				wgConfigs = append(wgConfigs, result.WgConfig)
				// refused: too soon after the last
				refused, err := CreateProxyWgConfig(
					&ProxyWgConfigArgs{ClientId: *created.ClientId},
					userSession,
					DefaultProxyWgSettings(),
				)
				if err != nil || refused.Error == nil {
					t.Fatalf("a second config at once: %v %+v", err, refused)
				}
				testListedWgProxy(t, userSession, *created.ClientId)
				testProxyWgHostPeers(t, ctx, hostBlock, created.ProxyConfigResult.ProxyId, server.NowUtc())
			}
		})
		if !strings.Contains(captured, "the capture sees lines") {
			t.Fatal("the capture sees nothing")
		}
		if len(wgConfigs) != 4 {
			t.Fatalf("%d configs", len(wgConfigs))
		}
		requireNoTestSecrets(t, "the logs", captured, wgConfigs...)
	})
}
