package model

// The WireGuard configs with a shared secret, against the database: a create,
// which has one by default, a create that asks for one, a new config of a proxy
// that exists, a config without one from before, what is stored and listed,
// what a proxy host reads, and every refusal.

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

	"github.com/prometheus/client_golang/prometheus/testutil"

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

// Creates a WireGuard proxy whose config has no secret, as a create that did not
// ask for one got before every new config had one (2026-12-09): with
// wg_preshared_key asked.
func createTestWgProxyWithoutSecret(t testing.TB, userSession *session.ClientSession) *AuthNetworkClientResult {
	t.Helper()
	defer server.Config.PushSimpleResource("proxy.yml", []byte("wg_preshared_key: asked\n"))()
	result := createTestWgProxy(t, userSession, false)
	if result.Error != nil || result.ProxyConfigResult == nil || result.ProxyConfigResult.WgConfig == nil ||
		result.ProxyConfigResult.WgConfig.HasPresharedKey {
		t.Fatalf("the create without a secret answered %+v", result.Error)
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
	active, _, err := GetActiveProxyTunnelClients(ctx, hostBlock.host, hostBlock.block)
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
// older host sees a peer. With asked, a create that does not ask is what it was.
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

		// with asked, a create that does not ask: the config of before, stored
		// and listed
		plain := createTestWgProxyWithoutSecret(t, userSession)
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
// that holds other keys. By default every create needs one, so a create that
// does not ask is refused the same way; with asked or off it goes on without a
// secret.
func TestCreateProxyClientWithPresharedKeyRefusesWithoutAHost(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 64)
		_, userSession := authClientTestNetwork(ctx, "test")

		requireCreateRefused := func(what string, presharedKey bool) {
			t.Helper()
			before := authClientTestWritesNow(ctx)
			result := createTestWgProxy(t, userSession, presharedKey)
			if result.Error == nil || !result.Error.WgPresharedKeyUnavailable || result.ClientId != nil || result.ProxyConfigResult != nil {
				t.Fatalf("%s: answered %+v", what, result)
			}
			if after := authClientTestWritesNow(ctx); after != before {
				t.Fatalf("%s: the refusal wrote %+v, was %+v", what, after, before)
			}
		}
		// by default a create that does not ask needs the secret too
		requireRefused := func(what string) {
			t.Helper()
			requireCreateRefused(what, true)
			requireCreateRefused(what+", not asked", false)
		}
		// with asked or off, a create that does not ask goes on without one
		requireRefusedWhenAsked := func(what string) {
			t.Helper()
			requireCreateRefused(what, true)
			if plain := createTestWgProxy(t, userSession, false); plain.Error != nil || plain.ProxyConfigResult.WgConfig == nil || plain.ProxyConfigResult.WgConfig.HasPresharedKey {
				t.Fatalf("%s: a create without a secret answered %+v", what, plain.Error)
			}
		}

		requireRefused("no block says it sets secrets")
		func() {
			defer server.Config.PushSimpleResource("proxy.yml", []byte("wg_preshared_key: asked\n"))()
			requireRefusedWhenAsked("asked, and no block says it sets secrets")
		}()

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
			requireRefusedWhenAsked("secrets are off")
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

// How many WireGuard config requests the counter holds for the labels.
func testProxyWgConfigRequests(op string, secret string, result string) float64 {
	return testutil.ToFloat64(proxyWgConfigRequestsCounter.WithLabelValues(op, secret, result))
}

// A create that does not ask for a secret gets one, with no proxy.yml key set
// (owner, 2026-12-09: "Every new config"). Until then such a create got a
// config without one, and no client of ours asks. The answer holds the secret
// once, in a PresharedKey line; the row holds it sealed; the host adds the peer
// with it; neither the stored json nor the list holds the secret, the private
// key or the config; and the create counts as one with a secret. With no block
// that can set secrets the create is refused and writes nothing, never answered
// without the secret.
func TestCreateProxyClientWithoutAskingGetsPresharedKey(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")

		withSecretBefore := testProxyWgConfigRequests(proxyWgConfigOpCreate, "yes", proxyWgConfigResultOk)
		withoutSecretBefore := testProxyWgConfigRequests(proxyWgConfigOpCreate, "no", proxyWgConfigResultOk)
		created := createTestWgProxy(t, userSession, false)
		if created.Error != nil || created.ProxyConfigResult == nil || created.ProxyConfigResult.WgConfig == nil {
			t.Fatalf("the create answered %+v", created.Error)
		}
		proxyId := created.ProxyConfigResult.ProxyId
		wgConfig := created.ProxyConfigResult.WgConfig
		if !wgConfig.HasPresharedKey || wgConfig.PresharedKey == "" ||
			strings.Count(wgConfig.Config, "PresharedKey = "+wgConfig.PresharedKey.Reveal()+"\n") != 1 ||
			!strings.Contains(wgConfig.Config, "PrivateKey = "+wgConfig.ClientPrivateKey+"\n") {
			t.Fatal("a create that did not ask got a config without a secret")
		}
		connect.AssertEqual(t, testProxyWgConfigRequests(proxyWgConfigOpCreate, "yes", proxyWgConfigResultOk)-withSecretBefore, float64(1))
		connect.AssertEqual(t, testProxyWgConfigRequests(proxyWgConfigOpCreate, "no", proxyWgConfigResultOk)-withoutSecretBefore, float64(0))

		_, _, proxyClientJson := testProxyClientRow(ctx, proxyId)
		requireNoTestSecrets(t, "the stored json", proxyClientJson, wgConfig)
		rows := testProxyWgRows(ctx, proxyId)
		if len(rows) != 1 || rows[0].clientPublicKey != wgConfig.ClientPublicKey || rows[0].sealed == nil || rows[0].expireTime != nil {
			t.Fatalf("rows = %+v", rows)
		}
		peers := testProxyWgHostPeers(t, ctx, hostBlock, proxyId, server.NowUtc())
		if len(peers) != 1 || !peers[0].Preshared || peers[0].PresharedKey != wgConfig.PresharedKey ||
			peers[0].ClientPublicKey != wgConfig.ClientPublicKey || peers[0].ClientIpv4 != wgConfig.ClientIpv4 {
			t.Fatalf("the host reads %v", peers)
		}
		listed, listJson := testListedWgProxy(t, userSession, *created.ClientId)
		requireNoTestSecrets(t, "the list", listJson, wgConfig)
		if listed.WgConfig == nil || !listed.WgConfig.HasPresharedKey || listed.WgConfig.Config != "" || listed.WgConfig.ClientPrivateKey != "" ||
			listed.WgConfig.ClientPublicKey != wgConfig.ClientPublicKey {
			t.Fatalf("the list shows %v", listed.WgConfig)
		}

		// no block that can set secrets: refused, never made without one
		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, proxyWgSecretCapabilityKey(hostBlock.host, hostBlock.block)).Err())
		})
		noHostBefore := testProxyWgConfigRequests(proxyWgConfigOpCreate, "yes", proxyWgConfigResultNoHost)
		writesBefore := authClientTestWritesNow(ctx)
		refused := createTestWgProxy(t, userSession, false)
		if refused.Error == nil || !refused.Error.WgPresharedKeyUnavailable || refused.ClientId != nil || refused.ProxyConfigResult != nil {
			t.Fatalf("without a host that sets secrets the create answered %+v", refused)
		}
		if writes := authClientTestWritesNow(ctx); writes != writesBefore {
			t.Fatalf("the refusal wrote %+v, was %+v", writes, writesBefore)
		}
		connect.AssertEqual(t, testProxyWgConfigRequests(proxyWgConfigOpCreate, "yes", proxyWgConfigResultNoHost)-noHostBefore, float64(1))
		connect.AssertEqual(t, testProxyWgConfigRequests(proxyWgConfigOpCreate, "no", proxyWgConfigResultOk)-withoutSecretBefore, float64(0))
	})
}

// A config made without a secret, before every new config had one, works as it
// did once they all do: its json is unchanged, the host adds its peer without a
// secret, and the list still shows its config, while the network's next proxy
// gets a secret. Without a block that can set secrets, which refuses every new
// create, the host still adds it. Only a new config of its own replaces it
// (TestCreateProxyWgConfigReplacesAConfig).
func TestProxyWgConfigWithoutSecretKeepsWorking(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		setTestProxyWgHost(t, ctx, hostBlock)
		_, userSession := authClientTestNetwork(ctx, "test")

		old := createTestWgProxyWithoutSecret(t, userSession)
		oldProxyId := old.ProxyConfigResult.ProxyId
		oldConfig := old.ProxyConfigResult.WgConfig
		_, _, oldJson := testProxyClientRow(ctx, oldProxyId)

		requireOldWorks := func(what string) {
			t.Helper()
			clientIpv4, clientPublicKey, proxyClientJson := testProxyClientRow(ctx, oldProxyId)
			if proxyClientJson != oldJson || clientIpv4 == nil || *clientIpv4 != Ipv4ToInt(oldConfig.ClientIpv4) ||
				clientPublicKey == nil || *clientPublicKey != oldConfig.ClientPublicKey {
				t.Fatalf("%s: the proxy's row changed", what)
			}
			if rows := testProxyWgRows(ctx, oldProxyId); len(rows) != 0 {
				t.Fatalf("%s: the proxy has rows %+v", what, rows)
			}
			peers := testProxyWgHostPeers(t, ctx, hostBlock, oldProxyId, server.NowUtc())
			if len(peers) != 1 || peers[0].Preshared || peers[0].PresharedKey != "" || peers[0].SecretUnreadable() ||
				peers[0].ClientPublicKey != oldConfig.ClientPublicKey || peers[0].ClientIpv4 != oldConfig.ClientIpv4 ||
				peers[0].ProxyPublicKey != oldConfig.ProxyPublicKey || peers[0].ExpireTime != nil {
				t.Fatalf("%s: the host reads %v", what, peers)
			}
			listed, _ := testListedWgProxy(t, userSession, *old.ClientId)
			if listed.WgConfig == nil || listed.WgConfig.HasPresharedKey || listed.WgConfig.Config != oldConfig.Config ||
				listed.WgConfig.ClientPrivateKey != oldConfig.ClientPrivateKey || strings.Contains(listed.WgConfig.Config, "PresharedKey") {
				t.Fatalf("%s: the list shows %v", what, listed.WgConfig)
			}
		}

		// every new config has a secret now
		created := createTestWgProxy(t, userSession, false)
		if created.Error != nil || created.ProxyConfigResult == nil || created.ProxyConfigResult.WgConfig == nil ||
			!created.ProxyConfigResult.WgConfig.HasPresharedKey {
			t.Fatalf("the next create answered %+v without a secret", created.Error)
		}
		requireOldWorks("beside a config with a secret")

		server.Redis(ctx, func(r server.RedisClient) {
			server.Raise(r.Del(ctx, proxyWgSecretCapabilityKey(hostBlock.host, hostBlock.block)).Err())
		})
		if refused := createTestWgProxy(t, userSession, false); refused.Error == nil || !refused.Error.WgPresharedKeyUnavailable {
			t.Fatalf("without a host that sets secrets a create answered %+v", refused.Error)
		}
		requireOldWorks("with no block that sets secrets")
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

		plain := createTestWgProxyWithoutSecret(t, userSession)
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
		plain := createTestWgProxyWithoutSecret(t, userSession)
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
			loadServerProxyConfig, readConfig, readAgain := LoadServerProxyConfig, readServerProxyConfig, serverProxyConfigReadAgain
			LoadServerProxyConfig = func() ServerProxyConfig { return ServerProxyConfig{} }
			readServerProxyConfig = func() (ServerProxyConfig, error) { return ServerProxyConfig{}, nil }
			serverProxyConfigReadAgain = &serverProxyConfigAgain{}
			defer func() {
				LoadServerProxyConfig, readServerProxyConfig, serverProxyConfigReadAgain = loadServerProxyConfig, readConfig, readAgain
			}()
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

// The hourly sweep of replaced peers past their expire_time: a replaced peer
// stays until then and goes at it, with its sealed secret; its proxy's hosts
// read a change and no longer get it; a batch takes at most its limit; a
// current peer never goes; the json of a proxy from before the table loses the
// replaced config with its peer; and the addresses the replaced peers held,
// the pool's only free ones, are drawn by new peers. Its deletes count under
// the retention counter's table.
func TestRemoveExpiredProxyWgPeers(t *testing.T) {
	runTestProxyWg(t, func(t testing.TB, hostBlock testProxyWgHostBlock) {
		ctx := context.Background()
		defer Testing_LiftProxyClientLimits()()
		// four addresses: each proxy's current and replaced peer
		setTestProxyAliasIpv4Pool(t, ctx, "10.251.0.1", 4)
		AnnounceProxyWgSecretCapability(ctx, hostBlock.host, hostBlock.block, time.Hour)
		_, userSession := authClientTestNetwork(ctx, "test")

		// a proxy with a secret, and one from before the table, whose json
		// keeps its first config while that config's peer works
		withSecret := createTestWgProxy(t, userSession, true)
		plain := createTestWgProxyWithoutSecret(t, userSession)

		now := server.NowUtc().Truncate(time.Second)
		defer Testing_SetProxyWgConfigNow(func() time.Time { return now })()
		type testProxy struct {
			proxyId  server.Id
			clientId server.Id
			replaced *WgConfig
			current  *WgConfig
		}
		var proxies []testProxy
		var expireTime time.Time
		for _, created := range []*AuthNetworkClientResult{withSecret, plain} {
			made, err := CreateProxyWgConfig(&ProxyWgConfigArgs{ClientId: *created.ClientId}, userSession, DefaultProxyWgSettings())
			if err != nil || made.Error != nil || made.WgConfig == nil || made.PreviousExpireTime == nil {
				t.Fatalf("the new config: %v %+v", err, made)
			}
			expireTime = *made.PreviousExpireTime
			proxies = append(proxies, testProxy{
				proxyId:  created.ProxyConfigResult.ProxyId,
				clientId: *created.ClientId,
				replaced: created.ProxyConfigResult.WgConfig,
				current:  made.WgConfig,
			})
		}
		plainProxyId := plain.ProxyConfigResult.ProxyId
		_, _, plainJson := testProxyClientRow(ctx, plainProxyId)
		if stored, err := parseProxyClientJson(plainJson); err != nil || stored.WgConfig == nil ||
			stored.WgConfig.ClientPublicKey != plain.ProxyConfigResult.WgConfig.ClientPublicKey {
			t.Fatal("the json lost its first config before that config's peer ended")
		}

		// before the expire time, nothing goes
		if removed := RemoveExpiredProxyWgPeers(ctx, expireTime.Add(-time.Second), 100); removed != 0 {
			t.Fatalf("removed %d before the expire time", removed)
		}
		for _, p := range proxies {
			if rows := testProxyWgRows(ctx, p.proxyId); len(rows) != 2 || rows[1].clientPublicKey != p.replaced.ClientPublicKey {
				t.Fatalf("rows = %+v", rows)
			}
		}

		changeIds := map[server.Id]int64{}
		for _, p := range proxies {
			changeIds[p.proxyId] = testLatestProxyClientChangeId(ctx, p.proxyId)
		}
		deletedRows := func() float64 {
			return testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableProxyClientWgPeer))
		}
		deletedBefore := deletedRows()

		// at the expire time both go, a batch at most its limit
		for i, want := range []int64{1, 1, 0} {
			if removed := RemoveExpiredProxyWgPeers(ctx, expireTime, 1); removed != want {
				t.Fatalf("batch %d removed %d, want %d", i, removed, want)
			}
		}
		if moved := deletedRows() - deletedBefore; moved != 2 {
			t.Fatalf("the deleted row counter moved by %v, want 2", moved)
		}
		for _, p := range proxies {
			rows := testProxyWgRows(ctx, p.proxyId)
			if len(rows) != 1 || rows[0].clientPublicKey != p.current.ClientPublicKey || rows[0].expireTime != nil || rows[0].sealed == nil {
				t.Fatalf("rows = %+v", rows)
			}
			// the hosts read the change, and no longer get the replaced peer,
			// even at a time it still worked
			if testLatestProxyClientChangeId(ctx, p.proxyId) <= changeIds[p.proxyId] {
				t.Fatal("no change row for the sweep")
			}
			since, _, err := GetProxyClientsSince(ctx, hostBlock.host, hostBlock.block, changeIds[p.proxyId]+1)
			if err != nil {
				t.Fatal(err)
			}
			if since[p.proxyId] == nil {
				t.Fatal("a host does not read the sweep's change")
			}
			for name, peers := range map[string][]*ProxyWgPeer{
				"the change": since[p.proxyId].HostWgPeers(expireTime.Add(-time.Second)),
				"every read": testProxyWgHostPeers(t, ctx, hostBlock, p.proxyId, expireTime.Add(-time.Second)),
			} {
				if len(peers) != 1 || peers[0].ClientPublicKey != p.current.ClientPublicKey || peers[0].PresharedKey != p.current.PresharedKey {
					t.Fatalf("%s reads %v", name, peers)
				}
			}
		}
		// the json's first config went with its peer, private key and all
		_, _, plainJson = testProxyClientRow(ctx, plainProxyId)
		if stored, err := parseProxyClientJson(plainJson); err != nil || stored.WgConfig != nil {
			t.Fatal("the json kept its first config after that config's peer ended")
		}
		requireNoTestSecrets(t, "the stored json", plainJson, plain.ProxyConfigResult.WgConfig)
		// and the list shows the current config, without one that stops
		for _, p := range proxies {
			listed, listJson := testListedWgProxy(t, userSession, p.clientId)
			requireNoTestSecrets(t, "the list", listJson, p.replaced, p.current)
			if listed.WgConfig == nil || listed.WgConfig.ClientPublicKey != p.current.ClientPublicKey || listed.WgConfig.PreviousExpireTime != nil {
				t.Fatalf("the list shows %v", listed.WgConfig)
			}
		}

		// a current peer never goes
		if removed := RemoveExpiredProxyWgPeers(ctx, expireTime.Add(365*24*time.Hour), 100); removed != 0 {
			t.Fatalf("removed %d current peers", removed)
		}
		for _, p := range proxies {
			if rows := testProxyWgRows(ctx, p.proxyId); len(rows) != 1 || rows[0].clientPublicKey != p.current.ClientPublicKey {
				t.Fatalf("rows = %+v", rows)
			}
		}

		// the addresses the replaced peers held, the pool's only free ones, are
		// drawn by new peers
		freed := map[string]bool{}
		for _, p := range proxies {
			freed[p.replaced.ClientIpv4.String()] = true
		}
		for range 2 {
			drawn := createTestWgProxy(t, userSession, true)
			if drawn.Error != nil || drawn.ProxyConfigResult == nil || drawn.ProxyConfigResult.WgConfig == nil {
				t.Fatalf("a new peer found no address: %+v", drawn.Error)
			}
			address := drawn.ProxyConfigResult.WgConfig.ClientIpv4.String()
			if !freed[address] {
				t.Fatalf("a new peer drew %s, not a freed address", address)
			}
			delete(freed, address)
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
				var created *AuthNetworkClientResult
				if presharedKey {
					created = createTestWgProxy(t, userSession, true)
				} else {
					// a config without a secret, which the list shows again
					created = createTestWgProxyWithoutSecret(t, userSession)
				}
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
