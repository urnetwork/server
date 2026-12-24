package model

// The OpenVPN profiles of hosted proxies, against the database: a create with
// a proxy, a new profile of a proxy that exists, revoking, the sweep of
// expired profiles, what is stored and listed, what a proxy host reads, and
// every refusal. The trust (CA, server certificate, tls-crypt-v2 key) is made
// for each test and pushed into the vault; no key is in the repository.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/proxy/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

const testOpenVpnPort = 11194

// Makes a CA, a server certificate and a tls-crypt-v2 key, puts them in the
// vault, gives every configured block an OpenVPN port and has every block say
// it serves OpenVPN. Returns the CA certificate.
func setTestOpenVpn(t testing.TB, ctx context.Context) []byte {
	t.Helper()
	now := time.Now()
	caCert, caKey, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN test CA", now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, now.Add(-time.Hour), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tlsCryptV2Key, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	config, err := yaml.Marshal(&OpenVpnVaultConfig{
		CaCert:               string(caCert),
		ServerCert:           string(serverCert),
		ServerKey:            string(serverKey),
		TlsCryptV2ServerKeys: []string{string(tlsCryptV2Key.Pem())},
	})
	if err != nil {
		t.Fatal(err)
	}
	issuerConfig, err := yaml.Marshal(&openVpnIssuerVaultConfig{CaKey: string(caKey)})
	if err != nil {
		t.Fatal(err)
	}
	popConfig := server.Vault.PushSimpleResource("openvpn.yml", config)
	popIssuer := server.Vault.PushSimpleResource("openvpn_issuer.yml", issuerConfig)

	loadServerProxyConfig := LoadServerProxyConfig
	proxyConfig := loadServerProxyConfig()
	hosts := map[string]map[string]map[string]int{}
	for host, blocks := range proxyConfig.Hosts {
		hosts[host] = map[string]map[string]int{}
		for block, ports := range blocks {
			hosts[host][block] = map[string]int{}
			for service, port := range ports {
				hosts[host][block][service] = port
			}
			hosts[host][block][ProxyOpenVpnService] = testOpenVpnPort
		}
	}
	proxyConfig.Hosts = hosts
	LoadServerProxyConfig = func() ServerProxyConfig { return proxyConfig }
	t.Cleanup(func() {
		LoadServerProxyConfig = loadServerProxyConfig
		popIssuer()
		popConfig()
	})
	Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
	return caCert
}

func runTestOpenVpn(t *testing.T, callback func(t testing.TB, ctx context.Context)) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer Testing_SetEnforceFeatures(false)()
		defer Testing_LiftProxyClientLimits()()
		ctx := context.Background()
		setTestOpenVpn(t, ctx)
		callback(t, ctx)
	})
}

func createTestOpenVpnProxy(t testing.TB, userSession *session.ClientSession, proxyConfig *ProxyConfig) *AuthNetworkClientResult {
	t.Helper()
	proxyConfig.InitialDeviceState = &ExtendedProxyDeviceState{
		ProxyDeviceState: ProxyDeviceState{Location: authClientTestBestAvailableLocation()},
	}
	result, err := AuthNetworkClient(
		&AuthNetworkClientArgs{
			Description: "proxy",
			DeviceSpec:  "ur.io proxy openvpn",
			ProxyConfig: proxyConfig,
		},
		userSession,
	)
	if err != nil {
		t.Fatalf("create: %s", err)
	}
	return result
}

type testOpenVpnRow struct {
	profileId         server.Id
	transport         string
	certificateSha256 []byte
	expireTime        *time.Time
}

func testOpenVpnRows(ctx context.Context, proxyId server.Id) (rows []testOpenVpnRow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT profile_id, transport, certificate_sha256, expire_time
			FROM proxy_client_openvpn_profile
			WHERE proxy_id = $1
			ORDER BY expire_time DESC NULLS FIRST, create_time DESC
			`,
			proxyId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row testOpenVpnRow
				server.Raise(result.Scan(&row.profileId, &row.transport, &row.certificateSha256, &row.expireTime))
				rows = append(rows, row)
			}
		})
	})
	return
}

// The certificate's SHA-256, from its PEM.
func testOpenVpnCertificateSha256(t testing.TB, certPem string) [32]byte {
	t.Helper()
	block, _ := pem.Decode([]byte(certPem))
	if block == nil {
		t.Fatalf("no certificate")
	}
	return sha256.Sum256(block.Bytes)
}

func TestCreateOpenVpnProxy(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")

		for _, transport := range []string{"", proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
			result := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true, OpenVpnTransport: transport})
			if result.Error != nil || result.ProxyConfigResult == nil {
				t.Fatalf("create %q: %+v", transport, result.Error)
			}
			proxyResult := result.ProxyConfigResult
			if proxyResult.WgConfig != nil {
				t.Fatalf("an OpenVPN proxy has a WireGuard config")
			}
			profile := proxyResult.OpenVpnProfile
			if profile == nil {
				t.Fatalf("no profile")
			}
			wantTransport := transport
			if wantTransport == "" {
				wantTransport = proxy.OpenVpnTransportUdp
			}
			wantProto := map[string]string{"udp": "proto udp\n", "tcp": "proto tcp-client\n"}[wantTransport]
			for _, want := range []string{
				fmt.Sprintf("remote %s %d\n", proxyResult.ProxyHost, testOpenVpnPort),
				wantProto,
				"tls-version-min 1.3\n",
				"data-ciphers AES-256-GCM\n",
				"<tls-crypt-v2>",
				"-----BEGIN PRIVATE KEY-----",
				"# URnetwork OpenVPN profile " + profile.ProfileId.String(),
			} {
				if !strings.Contains(profile.Ovpn, want) {
					t.Fatalf("the profile lacks %q:\n%s", want, profile.Ovpn)
				}
			}
			if profile.Transport != wantTransport || profile.Port != testOpenVpnPort || profile.ServerName != proxyResult.ProxyHost ||
				profile.ClientKey == "" || profile.TlsCryptV2Key == "" || profile.CaCert == "" ||
				profile.VerifyX509Name != proxy.OpenVpnServerName || profile.DataCipher != "AES-256-GCM" || profile.TlsVersionMin != "1.3" {
				t.Fatalf("profile = %+v", profile)
			}

			// stored: the certificate's SHA-256 and the transport, no key
			rows := testOpenVpnRows(ctx, proxyResult.ProxyId)
			if len(rows) != 1 || rows[0].profileId != profile.ProfileId || rows[0].transport != wantTransport || rows[0].expireTime != nil {
				t.Fatalf("rows = %+v", rows)
			}
			if sha := testOpenVpnCertificateSha256(t, profile.ClientCert); string(rows[0].certificateSha256) != string(sha[:]) {
				t.Fatalf("the stored certificate sha differs")
			}
			_, _, proxyClientJson := testProxyClientRow(ctx, proxyResult.ProxyId)
			for _, secret := range []string{profile.ClientKey, profile.TlsCryptV2Key, "openvpn_profiles", "PRIVATE KEY"} {
				if strings.Contains(proxyClientJson, strings.TrimSpace(secret)) {
					t.Fatalf("the stored proxy client holds %q", secret)
				}
			}

			// what the proxy's host reads
			proxyClients, _, err := GetProxyClientsSince(ctx, proxyResult.ProxyHost, proxyResult.Block, 0)
			if err != nil {
				t.Fatal(err)
			}
			hostProfiles := proxyClients[proxyResult.ProxyId].HostOpenVpnProfiles(time.Now())
			if len(hostProfiles) != 1 || hostProfiles[0].ProfileId != profile.ProfileId ||
				hostProfiles[0].CertificateSha256 != testOpenVpnCertificateSha256(t, profile.ClientCert) {
				t.Fatalf("host profiles = %+v", hostProfiles)
			}
			// the warmup's read of the one proxy too
			warmed, err := GetProxyClient(ctx, proxyResult.ProxyId)
			if err != nil || len(warmed.HostOpenVpnProfiles(time.Now())) != 1 || !warmed.OpenVpnProfilesLoaded() {
				t.Fatalf("warmup read: %v %+v", err, warmed)
			}
			// a delivery of the change reads the same
			proxyClients, _, err = GetProxyClientsSince(ctx, proxyResult.ProxyHost, proxyResult.Block, proxyResult.ChangeId)
			if err != nil || len(proxyClients[proxyResult.ProxyId].HostOpenVpnProfiles(time.Now())) != 1 {
				t.Fatalf("delivery: %v %+v", err, proxyClients[proxyResult.ProxyId])
			}
		}

		// the list shows the public fields, never the file or its keys
		proxies, err := GetNetworkProxies(userSession)
		if err != nil {
			t.Fatal(err)
		}
		listed := 0
		for _, client := range proxies.Clients {
			if client.ProxyClient == nil {
				continue
			}
			for _, profile := range client.ProxyClient.OpenVpnProfiles {
				listed += 1
				if profile.Ovpn != "" || profile.ClientKey != "" || profile.TlsCryptV2Key != "" || profile.ClientCert != "" ||
					profile.Port != testOpenVpnPort || profile.Transport == "" || profile.ExpireTime != nil {
					t.Fatalf("listed = %+v", profile)
				}
			}
			listJson, err := json.Marshal(client)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(listJson), "PRIVATE KEY") || strings.Contains(string(listJson), "tls-crypt-v2 client key") {
				t.Fatalf("the list shows a key: %s", listJson)
			}
		}
		if listed != 3 {
			t.Fatalf("listed %d profiles", listed)
		}
	})
}

func TestCreateOpenVpnProxyRefusals(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		countProxies := func() int {
			proxies, err := GetNetworkProxies(userSession)
			if err != nil {
				t.Fatal(err)
			}
			return len(proxies.Clients)
		}
		refuse := func(what string, proxyConfig *ProxyConfig, check func(*AuthNetworkClientError) bool) {
			t.Helper()
			before := countProxies()
			result := createTestOpenVpnProxy(t, userSession, proxyConfig)
			if result.Error == nil || result.Error.Message == "" || result.ClientId != nil || !check(result.Error) {
				t.Fatalf("%s: %+v", what, result.Error)
			}
			if after := countProxies(); after != before {
				t.Fatalf("%s: the refusal made a proxy", what)
			}
		}
		messageOnly := func(refusal *AuthNetworkClientError) bool {
			return !refusal.UpgradeRequired && !refusal.OpenVpnUnavailable
		}
		refuse("wireguard and openvpn", &ProxyConfig{EnableOpenVpn: true, EnableWg: true}, messageOnly)
		refuse("an unknown transport", &ProxyConfig{EnableOpenVpn: true, OpenVpnTransport: "quic"}, messageOnly)
		func() {
			defer Testing_SetEnforceFeatures(true)()
			refuse("a plan without OpenVPN", &ProxyConfig{EnableOpenVpn: true}, func(refusal *AuthNetworkClientError) bool {
				return refusal.UpgradeRequired && strings.Contains(refusal.Message, "UR Pro")
			})
		}()
		func() {
			// no block says it serves OpenVPN
			for host, blocks := range LoadServerProxyConfig().Hosts {
				for block := range blocks {
					server.Redis(ctx, func(r server.RedisClient) {
						server.Raise(r.Del(ctx, proxyOpenVpnCapabilityKey(host, block)).Err())
					})
				}
			}
			defer Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
			refuse("no host serves OpenVPN", &ProxyConfig{EnableOpenVpn: true}, func(refusal *AuthNetworkClientError) bool {
				return refusal.OpenVpnUnavailable
			})
		}()
		func() {
			// a block that serves OpenVPN with another trust
			for host, blocks := range LoadServerProxyConfig().Hosts {
				for block := range blocks {
					AnnounceProxyOpenVpnCapability(ctx, host, block, []string{"ca:0000", "tc:0000"}, time.Hour)
				}
			}
			defer Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
			refuse("a host with another trust", &ProxyConfig{EnableOpenVpn: true}, func(refusal *AuthNetworkClientError) bool {
				return refusal.OpenVpnUnavailable
			})
		}()
		func() {
			defer server.Vault.PushSimpleResource("openvpn_issuer.yml", []byte("ca_key: ''\n"))()
			refuse("no issuer", &ProxyConfig{EnableOpenVpn: true}, func(refusal *AuthNetworkClientError) bool {
				return refusal.OpenVpnUnavailable
			})
		}()

		// with Pro, the same create goes through
		result := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		if result.Error != nil || result.ProxyConfigResult.OpenVpnProfile == nil {
			t.Fatalf("create: %+v", result.Error)
		}
	})
}

func TestCreateProxyOpenVpnProfileReplacesAProfile(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		settings := DefaultProxyOpenVpnSettings()
		now := time.Now().UTC()
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		first := created.ProxyConfigResult.OpenVpnProfile

		// a new profile keeps the transport, and the first works 30 days more
		now = now.Add(2 * time.Minute)
		made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}, userSession, settings)
		if err != nil || made.Error != nil || made.OpenVpnProfile == nil {
			t.Fatalf("new: %v %+v", err, made.Error)
		}
		second := made.OpenVpnProfile
		if second.ProfileId == first.ProfileId || second.Transport != proxy.OpenVpnTransportUdp || second.Ovpn == "" {
			t.Fatalf("second = %+v", second)
		}
		if made.PreviousExpireTime == nil || !made.PreviousExpireTime.Equal(now.Add(settings.PreviousProfileTimeout)) {
			t.Fatalf("previous expire = %v", made.PreviousExpireTime)
		}
		rows := testOpenVpnRows(ctx, proxyId)
		if len(rows) != 2 || rows[0].profileId != second.ProfileId || rows[0].expireTime != nil ||
			rows[1].profileId != first.ProfileId || rows[1].expireTime == nil {
			t.Fatalf("rows = %+v", rows)
		}

		// at most one a minute
		refused, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}, userSession, settings)
		if err != nil || refused.Error == nil || !refused.Error.RateLimited || refused.OpenVpnProfile != nil {
			t.Fatalf("rate limit: %v %+v", err, refused.Error)
		}

		// a switch to tcp, ending the one before at once: the first ends too,
		// as any replaced before the current one does
		now = now.Add(2 * time.Minute)
		made, err = CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{
			ClientId:       *created.ClientId,
			Transport:      proxy.OpenVpnTransportTcp,
			RevokePrevious: true,
		}, userSession, settings)
		if err != nil || made.Error != nil || made.OpenVpnProfile.Transport != proxy.OpenVpnTransportTcp || made.PreviousExpireTime != nil {
			t.Fatalf("revoke previous: %v %+v %+v", err, made.Error, made)
		}
		if !strings.Contains(made.OpenVpnProfile.Ovpn, "proto tcp-client\n") {
			t.Fatalf("the tcp profile:\n%s", made.OpenVpnProfile.Ovpn)
		}
		rows = testOpenVpnRows(ctx, proxyId)
		if len(rows) != 1 || rows[0].profileId != made.OpenVpnProfile.ProfileId {
			t.Fatalf("rows = %+v", rows)
		}

		// the profiles a host reads from the change row: the new one alone
		proxyClients, _, err := GetProxyClientsSince(ctx, created.ProxyConfigResult.ProxyHost, created.ProxyConfigResult.Block, 0)
		if err != nil {
			t.Fatal(err)
		}
		if hostProfiles := proxyClients[proxyId].HostOpenVpnProfiles(now); len(hostProfiles) != 1 || hostProfiles[0].ProfileId != made.OpenVpnProfile.ProfileId {
			t.Fatalf("host profiles = %+v", hostProfiles)
		}
	})
}

func TestCreateProxyOpenVpnProfileRefusals(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		_, otherSession := authClientTestNetwork(ctx, "other")
		settings := DefaultProxyOpenVpnSettings()
		setTestProxyWgHost(t, ctx, requireTestProxyWgHostBlock(t, LoadServerProxyConfig().Hosts))

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		args := &ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}
		wg := createTestWgProxy(t, userSession, true)
		https := createTestOpenVpnProxy(t, userSession, &ProxyConfig{})

		refuse := func(what string, args *ProxyOpenVpnProfileArgs, clientSession *session.ClientSession, check func(*ProxyOpenVpnProfileError) bool) {
			t.Helper()
			result, err := CreateProxyOpenVpnProfile(args, clientSession, settings)
			if err != nil || result.OpenVpnProfile != nil || result.Error == nil || result.Error.Message == "" || !check(result.Error) {
				t.Fatalf("%s: %v %+v", what, err, result.Error)
			}
		}
		messageOnly := func(refusal *ProxyOpenVpnProfileError) bool {
			return !refusal.RateLimited && !refusal.Unavailable && !refusal.UpgradeRequired
		}
		refuse("another network", args, otherSession, messageOnly)
		refuse("no proxy", &ProxyOpenVpnProfileArgs{ClientId: server.NewId()}, userSession, messageOnly)
		refuse("a WireGuard proxy", &ProxyOpenVpnProfileArgs{ClientId: *wg.ClientId}, userSession, func(refusal *ProxyOpenVpnProfileError) bool {
			return strings.Contains(refusal.Message, "WireGuard")
		})
		refuse("an unknown transport", &ProxyOpenVpnProfileArgs{ClientId: *created.ClientId, Transport: "quic"}, userSession, messageOnly)
		clientJwt := *userSession.ByJwt
		clientJwt.ClientId = created.ClientId
		clientSession := *userSession
		clientSession.ByJwt = &clientJwt
		refuse("a client token", args, &clientSession, messageOnly)
		func() {
			defer Testing_SetEnforceFeatures(true)()
			refuse("a plan without OpenVPN", args, userSession, func(refusal *ProxyOpenVpnProfileError) bool { return refusal.UpgradeRequired })
		}()
		func() {
			host, block := created.ProxyConfigResult.ProxyHost, created.ProxyConfigResult.Block
			server.Redis(ctx, func(r server.RedisClient) {
				server.Raise(r.Del(ctx, proxyOpenVpnCapabilityKey(host, block)).Err())
			})
			defer Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
			refuse("a host that does not serve OpenVPN", args, userSession, func(refusal *ProxyOpenVpnProfileError) bool { return refusal.Unavailable })
		}()
		if rows := testOpenVpnRows(ctx, created.ProxyConfigResult.ProxyId); len(rows) != 1 {
			t.Fatalf("a refusal changed the proxy: %+v", rows)
		}

		// an HTTP-only proxy may add OpenVPN
		made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *https.ClientId}, userSession, settings)
		if err != nil || made.Error != nil || made.OpenVpnProfile == nil || made.PreviousExpireTime != nil {
			t.Fatalf("an HTTP-only proxy: %v %+v", err, made.Error)
		}
		// and none of the refusals spent the minute
		made, err = CreateProxyOpenVpnProfile(args, userSession, settings)
		if err != nil || made.Error != nil {
			t.Fatalf("after the refusals: %v %+v", err, made.Error)
		}
	})
}

func TestRevokeProxyOpenVpnProfiles(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		_, otherSession := authClientTestNetwork(ctx, "other")
		now := time.Now().UTC()
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()

		created := createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true})
		proxyId := created.ProxyConfigResult.ProxyId
		first := created.ProxyConfigResult.OpenVpnProfile.ProfileId
		now = now.Add(2 * time.Minute)
		made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}, userSession, DefaultProxyOpenVpnSettings())
		if err != nil || made.Error != nil {
			t.Fatalf("new: %v %+v", err, made.Error)
		}
		second := made.OpenVpnProfile.ProfileId

		refused, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId}, otherSession)
		if err != nil || refused.Error == nil || len(refused.RevokedProfileIds) != 0 {
			t.Fatalf("another network: %v %+v", err, refused)
		}
		unknown := server.NewId()
		refused, err = RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &unknown}, userSession)
		if err != nil || refused.Error == nil || refused.Error.Message != "Not an OpenVPN profile of this proxy." {
			t.Fatalf("an unknown profile: %v %+v", err, refused)
		}

		changeIdBefore := testLatestProxyClientChangeId(ctx, proxyId)
		revoked, err := RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId, ProfileId: &first}, userSession)
		if err != nil || revoked.Error != nil || len(revoked.RevokedProfileIds) != 1 || revoked.RevokedProfileIds[0] != first {
			t.Fatalf("revoke one: %v %+v", err, revoked)
		}
		if rows := testOpenVpnRows(ctx, proxyId); len(rows) != 1 || rows[0].profileId != second {
			t.Fatalf("rows = %+v", rows)
		}
		// the hosts read the change
		if testLatestProxyClientChangeId(ctx, proxyId) <= changeIdBefore {
			t.Fatalf("no change row for the revoke")
		}

		revoked, err = RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId}, userSession)
		if err != nil || revoked.Error != nil || len(revoked.RevokedProfileIds) != 1 || revoked.RevokedProfileIds[0] != second {
			t.Fatalf("revoke all: %v %+v", err, revoked)
		}
		// idempotent, and a repeat answers as the revoke did
		// (network_client_proxy_openvpn_revoke_repeat_test.go)
		revoked, err = RevokeProxyOpenVpnProfiles(&ProxyOpenVpnRevokeArgs{ClientId: *created.ClientId}, userSession)
		if err != nil || revoked.Error != nil || len(revoked.RevokedProfileIds) != 1 || revoked.RevokedProfileIds[0] != second {
			t.Fatalf("revoke again: %v %+v", err, revoked)
		}
		proxyClients, _, err := GetProxyClientsSince(ctx, created.ProxyConfigResult.ProxyHost, created.ProxyConfigResult.Block, 0)
		if err != nil {
			t.Fatal(err)
		}
		if profiles := proxyClients[proxyId].HostOpenVpnProfiles(now); len(profiles) != 0 {
			t.Fatalf("a host still reads %d profiles", len(profiles))
		}
		// the proxy goes on, and can have OpenVPN again
		now = now.Add(2 * time.Minute)
		made, err = CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}, userSession, DefaultProxyOpenVpnSettings())
		if err != nil || made.Error != nil || made.PreviousExpireTime != nil {
			t.Fatalf("after revoking all: %v %+v", err, made.Error)
		}
	})
}

// The hourly sweep of replaced profiles past their expire_time: a replaced
// profile stays until then and goes at it, its proxy's hosts read a change and
// no longer get it, a batch takes at most its limit, and a current profile
// never goes. Its deletes count under the retention counter's table.
func TestRemoveExpiredProxyOpenVpnProfiles(t *testing.T) {
	runTestOpenVpn(t, func(t testing.TB, ctx context.Context) {
		_, userSession := authClientTestNetwork(ctx, "test")
		settings := DefaultProxyOpenVpnSettings()
		now := time.Now().UTC()
		defer Testing_SetProxyOpenVpnNow(func() time.Time { return now })()

		// two proxies, each with a current profile and the one it replaced
		type testProxy struct {
			proxyId   server.Id
			proxyHost string
			block     string
			current   server.Id
			replaced  server.Id
		}
		var createdProxies []*AuthNetworkClientResult
		for range 2 {
			createdProxies = append(createdProxies, createTestOpenVpnProxy(t, userSession, &ProxyConfig{EnableOpenVpn: true}))
		}
		now = now.Add(2 * time.Minute)
		var proxies []testProxy
		var expireTime time.Time
		for _, created := range createdProxies {
			made, err := CreateProxyOpenVpnProfile(&ProxyOpenVpnProfileArgs{ClientId: *created.ClientId}, userSession, settings)
			if err != nil || made.Error != nil || made.OpenVpnProfile == nil || made.PreviousExpireTime == nil {
				t.Fatalf("new: %v %+v", err, made)
			}
			expireTime = *made.PreviousExpireTime
			proxies = append(proxies, testProxy{
				proxyId:   created.ProxyConfigResult.ProxyId,
				proxyHost: created.ProxyConfigResult.ProxyHost,
				block:     created.ProxyConfigResult.Block,
				current:   made.OpenVpnProfile.ProfileId,
				replaced:  created.ProxyConfigResult.OpenVpnProfile.ProfileId,
			})
		}

		// before the expire time, nothing goes
		if removed := RemoveExpiredProxyOpenVpnProfiles(ctx, expireTime.Add(-time.Second), 100); removed != 0 {
			t.Fatalf("removed %d before the expire time", removed)
		}
		for _, p := range proxies {
			if rows := testOpenVpnRows(ctx, p.proxyId); len(rows) != 2 || rows[1].profileId != p.replaced {
				t.Fatalf("rows = %+v", rows)
			}
		}

		changeIds := map[server.Id]int64{}
		for _, p := range proxies {
			changeIds[p.proxyId] = testLatestProxyClientChangeId(ctx, p.proxyId)
		}
		deletedRows := func() float64 {
			return testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(RetentionTableProxyClientOpenVpnProfile))
		}
		deletedBefore := deletedRows()

		// at the expire time both go, a batch at most its limit
		for i, want := range []int64{1, 1, 0} {
			if removed := RemoveExpiredProxyOpenVpnProfiles(ctx, expireTime, 1); removed != want {
				t.Fatalf("batch %d removed %d, want %d", i, removed, want)
			}
		}
		if moved := deletedRows() - deletedBefore; moved != 2 {
			t.Fatalf("the deleted row counter moved by %v, want 2", moved)
		}
		for _, p := range proxies {
			rows := testOpenVpnRows(ctx, p.proxyId)
			if len(rows) != 1 || rows[0].profileId != p.current || rows[0].expireTime != nil {
				t.Fatalf("rows = %+v", rows)
			}
			// the hosts read the change, and no longer get the replaced
			// profile, even at a time it was still live
			if testLatestProxyClientChangeId(ctx, p.proxyId) <= changeIds[p.proxyId] {
				t.Fatalf("no change row for the sweep")
			}
			proxyClients, _, err := GetProxyClientsSince(ctx, p.proxyHost, p.block, changeIds[p.proxyId]+1)
			if err != nil {
				t.Fatal(err)
			}
			proxyClient := proxyClients[p.proxyId]
			if proxyClient == nil {
				t.Fatalf("a host does not read the sweep's change")
			}
			if hostProfiles := proxyClient.HostOpenVpnProfiles(expireTime.Add(-time.Second)); len(hostProfiles) != 1 || hostProfiles[0].ProfileId != p.current {
				t.Fatalf("host profiles = %+v", hostProfiles)
			}
		}

		// a current profile never goes
		if removed := RemoveExpiredProxyOpenVpnProfiles(ctx, expireTime.Add(365*24*time.Hour), 100); removed != 0 {
			t.Fatalf("removed %d current profiles", removed)
		}
		for _, p := range proxies {
			if rows := testOpenVpnRows(ctx, p.proxyId); len(rows) != 1 || rows[0].profileId != p.current {
				t.Fatalf("rows = %+v", rows)
			}
		}
	})
}

func testLatestProxyClientChangeId(ctx context.Context, proxyId server.Id) (changeId int64) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT COALESCE(MAX(change_id), 0) FROM proxy_client_change WHERE proxy_id = $1`, proxyId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&changeId))
			}
		})
	})
	return
}

// A pro.yml without openvpn_proxy gives OpenVPN to the plans with WireGuard.
func TestOpenVpnProxyFeatureFollowsWireGuardWhenAbsent(t *testing.T) {
	yes := true
	no := false
	for _, c := range []struct {
		features proFeaturesYaml
		want     bool
	}{
		{proFeaturesYaml{WireguardProxy: true}, true},
		{proFeaturesYaml{WireguardProxy: false}, false},
		{proFeaturesYaml{WireguardProxy: true, OpenVpnProxy: &no}, false},
		{proFeaturesYaml{WireguardProxy: false, OpenVpnProxy: &yes}, true},
	} {
		if got := openVpnProxyFeature(c.features); got != c.want {
			t.Fatalf("%+v: %t", c.features, got)
		}
	}
	connect.AssertEqual(t, FeatureOpenVpnProxy, "openvpn_proxy")
}

// The files `bringyourctl proxy openvpn-keygen` prints load as the proxy
// hosts and the api read them.
func TestOpenVpnVaultFilesLoad(t *testing.T) {
	now := time.Now()
	caCert, caKey, err := proxy.GenerateOpenVpnCa("URnetwork OpenVPN CA", now.Add(-time.Hour), now.Add(OpenVpnCaValidity))
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, now.Add(-time.Hour), now.Add(OpenVpnServerCertificateValidity))
	if err != nil {
		t.Fatal(err)
	}
	tlsCryptV2Key, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	openVpnYml, issuerYml, err := OpenVpnVaultFiles(caCert, caKey, serverCert, serverKey, tlsCryptV2Key.Pem())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Vault.PushSimpleResource("openvpn.yml", openVpnYml)()
	defer server.Vault.PushSimpleResource("openvpn_issuer.yml", issuerYml)()

	config, err := LoadOpenVpnVaultConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.PinnedTls13CipherSuite() != 0 {
		t.Fatalf("config = %+v", config)
	}
	keyPems := [][]byte{}
	for _, keyPem := range config.TlsCryptV2ServerKeys {
		keyPems = append(keyPems, []byte(keyPem))
	}
	_, _, _, fingerprints, err := proxy.OpenVpnServerTrust([]byte(config.CaCert), []byte(config.ServerCert), []byte(config.ServerKey), keyPems...)
	if err != nil {
		t.Fatalf("a proxy host could not serve with the files: %v", err)
	}
	issuer, err := loadOpenVpnIssuer()
	if err != nil {
		t.Fatalf("the api could not issue with the files: %v", err)
	}
	// the api places profiles where the hosts' fingerprints match its own
	connect.AssertEqual(t, issuer.Fingerprints(), fingerprints)
	// its profiles name no groups, so a client with the hybrid key exchange
	// offers it, and a client whose OpenSSL lacks it still starts
	profile, err := issuer.IssueProfile(proxy.OpenVpnProfileId(server.NewId().Bytes()), "edge.example.com", 7134, proxy.OpenVpnTransportUdp, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(profile.Ovpn, "\n") {
		if strings.HasPrefix(line, "tls-groups") || strings.HasPrefix(line, "tls-ciphersuites") {
			t.Fatalf("the api's profile has %q", line)
		}
	}
	if strings.Contains(string(openVpnYml), "ca_key") || !strings.Contains(string(issuerYml), "PRIVATE KEY") {
		t.Fatalf("the CA key is in the wrong file")
	}

	// the key exchange is locked, not a setting: a file that names one is
	// refused, as is any setting the bridge does not have
	for _, bad := range []string{
		"key_exchange: hybrid_only\n",
		"key_exchange: hybrid_or_x25519\n",
		"tls_groups: X25519MLKEM768:X25519\n",
		"groups: [X25519MLKEM768, X25519]\n",
		"tls13_cipher_suit: TLS_AES_256_GCM_SHA384\n",
		"tls13_cipher_suite: TLS_AES_128_GCM_SHA256\n",
	} {
		func() {
			defer server.Vault.PushSimpleResource("openvpn.yml", append(append([]byte{}, openVpnYml...), bad...))()
			if _, err := LoadOpenVpnVaultConfig(); err == nil {
				t.Fatalf("openvpn.yml with %q loaded", bad)
			}
		}()
	}
}
