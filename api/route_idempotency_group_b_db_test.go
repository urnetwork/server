package api

// Group B of the idempotency keys (routeidempotency/routes.go): the routes
// that mint a credential, a secret, a code or a session, or spend a quota a
// repeat must not spend again. Each test sends one request twice with one key,
// as the transport resends a request whose answer was lost, through the real
// router against the database, and checks what the second copy did. Before the
// key every copy ran: the second minted another key, seedphrase, config, code,
// client or session, moved an exit again, or spent a budget and was refused,
// and the first answer, which nothing can show again, was lost for good.
//
// These tests use only the routes and the existing seams, so they also run
// against a server without the key, where they fail.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Serves a keyed POST through the real router as serveKeyed does, from
// remoteAddr and addressed to host; "" sends no key.
func (self *routeAccessDbFixture) serveKeyedFrom(ctx context.Context, path string, authorization string, key string, body any, remoteAddr string, host string) *httptest.ResponseRecorder {
	bodyBytes, err := json.Marshal(body)
	server.Raise(err)
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(bodyBytes))).WithContext(ctx)
	r.RemoteAddr = remoteAddr
	r.Host = host
	r.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	if key != "" {
		r.Header.Set(idempotencyTestKeyHeader, key)
	}
	w := httptest.NewRecorder()
	self.router.ServeHTTP(w, r)
	return w
}

// The resend was answered with the first copy's answer: 200 both times, and
// the same body.
func requireResendAnsweredFirst(t testing.TB, route string, first *httptest.ResponseRecorder, resent *httptest.ResponseRecorder) {
	t.Helper()
	if first.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", route, first.Code, first.Body.String())
	}
	if resent.Code != first.Code || resent.Body.String() != first.Body.String() {
		t.Fatalf("%s: the resend was answered %d %s, not the first answer %s", route, resent.Code, resent.Body.String(), first.Body.String())
	}
}

func decodeIdempotencyTestAnswer[T any](t testing.TB, route string, w *httptest.ResponseRecorder) *T {
	t.Helper()
	answer := new(T)
	if err := json.Unmarshal(w.Body.Bytes(), answer); err != nil {
		t.Fatalf("%s answered %d %s: %s", route, w.Code, w.Body.String(), err)
	}
	return answer
}

// Signs in with a seedphrase through the route, without a key; nil when the
// phrase does not sign in.
func (self *routeAccessDbFixture) seedphraseLogin(t testing.TB, seedphrase string) *model.AuthLoginResultNetwork {
	t.Helper()
	var login model.AuthLoginResult
	self.call(t, http.MethodPost, "/auth/login", "", map[string]any{"seedphrase": seedphrase}, http.StatusOK, &login)
	return login.Network
}

// The root cause for a credential: an API key request resent with its key
// mints one key, and the resend is answered with it. Only the key's digest is
// stored, so before the key the first answer's key stayed live with nobody
// holding it, and the resend minted a second.
func TestApiKeyResentWithKeyMintsOneKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()
		body := map[string]any{"name": "resent"}

		first := fixture.serveKeyed(ctx, "/account/api-key", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/account/api-key", fixture.root(), key, body)

		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Errorf("a resent API key request minted %d keys, want one", after-before)
		}
		requireResendAnsweredFirst(t, "/account/api-key", first, resent)
		created := decodeIdempotencyTestAnswer[model.CreateApiKeyResult](t, "/account/api-key", first)
		if created.Error != nil || !strings.HasPrefix(created.ApiKey, "urn_") {
			t.Fatalf("the API key request minted nothing: %s", first.Body.String())
		}
	})
}

// A first seedphrase request resent with its key is answered with the phrase,
// which signs in. Before the key the resend was answered that a seedphrase
// exists, and the phrase in the lost answer was never seen.
func TestGenerateSeedphraseResentWithKeyAnswersThePhrase(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/auth/generate-seedphrase", fixture.root(), key, map[string]any{})
		resent := fixture.serveKeyed(ctx, "/auth/generate-seedphrase", fixture.root(), key, map[string]any{})

		requireResendAnsweredFirst(t, "/auth/generate-seedphrase", first, resent)
		generated := decodeIdempotencyTestAnswer[controller.GenerateSeedphraseResult](t, "/auth/generate-seedphrase", first)
		if generated.Error != nil || generated.Seedphrase == "" {
			t.Fatalf("the seedphrase request made none: %s", first.Body.String())
		}
		if fixture.seedphraseLogin(t, generated.Seedphrase) == nil {
			t.Fatal("the answered seedphrase does not sign in")
		}
	})
}

// A new seedphrase request resent with its key replaces the phrase once, and
// the phrase in the first answer is the one that signs in. Before the key the
// resend replaced it again, so the phrase in the lost answer stopped working,
// and spent another of the day's five.
func TestRegenerateSeedphraseResentWithKeyKeepsThePhrase(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		var generated controller.GenerateSeedphraseResult
		fixture.call(t, http.MethodPost, "/auth/generate-seedphrase", fixture.root(), map[string]any{}, http.StatusOK, &generated)
		if generated.Error != nil || generated.Seedphrase == "" {
			t.Fatalf("no seedphrase to replace: %+v", generated.Error)
		}
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/auth/regenerate-seedphrase", fixture.root(), key, map[string]any{})
		resent := fixture.serveKeyed(ctx, "/auth/regenerate-seedphrase", fixture.root(), key, map[string]any{})

		regenerated := decodeIdempotencyTestAnswer[controller.RegenerateSeedphraseResult](t, "/auth/regenerate-seedphrase", first)
		if regenerated.Error != nil || regenerated.Seedphrase == "" || regenerated.Seedphrase == generated.Seedphrase {
			t.Fatalf("the request made no new seedphrase: %s", first.Body.String())
		}
		if fixture.seedphraseLogin(t, regenerated.Seedphrase) == nil {
			t.Error("the seedphrase in the first answer no longer signs in: the resend replaced it")
		}
		requireResendAnsweredFirst(t, "/auth/regenerate-seedphrase", first, resent)
	})
}

// Prepares the one synthetic WireGuard host block of the test config, with an
// address pool and the capability to set secrets, as the model's tests set
// them, with the features and proxy limits lifted for the test.
func installIdempotencyTestWgHost(t testing.TB, ctx context.Context) {
	t.Helper()
	t.Cleanup(model.Testing_SetEnforceFeatures(false))
	t.Cleanup(model.Testing_LiftProxyClientLimits())
	proxyHost, block := "", ""
	for host, blocks := range model.LoadServerProxyConfig().Hosts {
		for name, servicePorts := range blocks {
			if 0 < servicePorts["wg"] {
				proxyHost, block = host, name
			}
		}
	}
	if proxyHost == "" {
		t.Fatal("the test config has no WireGuard host block")
	}
	firstIpv4 := model.Ipv4ToInt(netip.MustParseAddr("10.251.0.1"))
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM proxy_client_ipv4`))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO proxy_client_ipv4 (sequence_id, client_ipv4)
				SELECT $1::bigint + i, $2::bigint + i
				FROM generate_series(0, $3::integer - 1) AS fixture(i)
			`,
			model.ProxyClientIpv4Count-64,
			firstIpv4,
			64,
		))
	})
	model.AnnounceProxyWgSecretCapability(ctx, proxyHost, block, time.Hour)
}

// A WireGuard proxy of the fixture's network, on the host block
// installIdempotencyTestWgHost prepared: its client and its proxy id.
func (self *routeAccessDbFixture) wgProxy(t testing.TB) (server.Id, server.Id) {
	t.Helper()
	var proxy model.AuthNetworkClientResult
	self.call(t, http.MethodPost, "/network/auth-client", self.root(), &model.AuthNetworkClientArgs{
		Description: "proxy",
		DeviceSpec:  "ur.io proxy wireguard",
		ProxyConfig: &model.ProxyConfig{
			EnableWg: true,
			InitialDeviceState: &model.ExtendedProxyDeviceState{
				ProxyDeviceState: model.ProxyDeviceState{
					Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
				},
			},
		},
	}, http.StatusOK, &proxy)
	if proxy.Error != nil || proxy.ClientId == nil || proxy.ProxyConfigResult == nil {
		t.Fatalf("no WireGuard proxy: %+v", proxy.Error)
	}
	return *proxy.ClientId, proxy.ProxyConfigResult.ProxyId
}

// A WireGuard config request resent with its key makes one config, and the
// resend is answered with it. Before the key the resend was refused by the
// minute's limit (or, past it, made a second config and demoted the first),
// and the config in the lost answer, shown only once, was lost.
func TestProxyWgConfigResentWithKeyMakesOneConfig(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		installIdempotencyTestWgHost(t, ctx)
		fixture := newRouteAccessDbFixture(t, ctx)
		proxyClientId, proxyId := fixture.wgProxy(t)
		key := server.NewId().String()
		body := map[string]any{"client_id": proxyClientId}

		first := fixture.serveKeyed(ctx, "/network/proxy/wg-config", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/network/proxy/wg-config", fixture.root(), key, body)

		config := decodeIdempotencyTestAnswer[model.ProxyWgConfigResult](t, "/network/proxy/wg-config", first)
		if config.Error != nil || config.WgConfig == nil {
			t.Fatalf("the config request made none: %s", first.Body.String())
		}
		// the config in the first answer is the proxy's current one: a second
		// config would have replaced it
		if current := idempotencyTestCount(
			ctx,
			`SELECT count(*) FROM proxy_client_wg_peer WHERE proxy_id = $1 AND expire_time IS NULL AND client_public_key = $2`,
			proxyId,
			config.WgConfig.ClientPublicKey,
		); current != 1 {
			t.Errorf("the config in the first answer is not the proxy's: a resend made another")
		}
		requireResendAnsweredFirst(t, "/network/proxy/wg-config", first, resent)
	})
}

// The unique-exit environment of the model's tests (model
// proxy_unique_exit_model_test.go): providers each with an egress key, drawn
// in their order, a clock that stands still, and the network on UR Pro.
func installIdempotencyTestUniqueExits(t testing.TB, ctx context.Context, networkId server.Id, addresses ...string) {
	t.Helper()
	// a best-available set asks for the caller's country, and the test config has no database of its own
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	now := server.NowUtc()
	providerClientIds := []server.Id{}
	for _, address := range addresses {
		providerClientId := server.NewId()
		model.SetProviderEgressLocation(ctx, &model.ProviderEgressLocation{
			ClientId:    providerClientId,
			LocationId:  server.NewId(),
			CountryCode: "us",
			ObservedAt:  now,
		})
		for i := range 2 {
			model.SetProviderEgressKey(ctx, providerClientId, netip.MustParseAddr(address), now.Add(time.Duration(i-2)*time.Minute))
		}
		providerClientIds = append(providerClientIds, providerClientId)
	}
	source := func(clientSession *session.ClientSession, specs []*model.ProviderSpec, excludeClientIds []server.Id, count int, exitClass string) ([]*model.FindProvidersProvider, error) {
		excluded := map[server.Id]bool{}
		for _, clientId := range excludeClientIds {
			excluded[clientId] = true
		}
		providers := []*model.FindProvidersProvider{}
		for _, providerClientId := range providerClientIds {
			if excluded[providerClientId] || count <= len(providers) {
				continue
			}
			providers = append(providers, &model.FindProvidersProvider{
				ClientId:                   providerClientId,
				EstimatedBytesPerSecond:    model.ByteCount(4_000_000),
				HasEstimatedBytesPerSecond: true,
			})
		}
		return providers, nil
	}
	restores := []func(){
		model.Testing_SetUniqueExitSweepClock(func() time.Time { return now }),
		model.Testing_SetUniqueExitRotateNow(func() time.Time { return now }),
		model.Testing_SetProxyClientCreatesPerMinute(0, 0),
		model.Testing_SetUniqueExitKeySecret([]byte(strings.Repeat("\x03", 32))),
		model.Testing_SetUniqueExitCandidateSource(source),
		model.Testing_SetUniqueExitSlotLike(func(ctx context.Context, clientIds []server.Id, settings *model.UniqueExitSettings) map[server.Id]bool {
			return map[server.Id]bool{}
		}),
	}
	t.Cleanup(func() {
		for i := len(restores) - 1; 0 <= i; i -= 1 {
			restores[i]()
		}
		model.Testing_ClearNetworkClientLimitCache()
	})
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, model.ByteCount(1024*1024), now, now.Add(24*time.Hour)))
	})
}

func idempotencyTestRotations(ctx context.Context, clientId server.Id) int {
	return idempotencyTestCount(
		ctx,
		`SELECT count(*) FROM proxy_exit_assignment WHERE proxy_client_id = $1 AND release_reason = $2`,
		clientId,
		model.ProxyExitReasonRotate,
	)
}

// A proxy's exit rotation resent with its key moves the proxy once, and the
// resend is answered with the new exit. Before the key the resend was refused
// by the minute's limit, so the caller was told the rotation failed after it
// happened (or, past the minute, moved the proxy again and spent another of
// the day's rotations).
func TestRotateProxyExitResentWithKeyRotatesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		installIdempotencyTestUniqueExits(t, ctx, fixture.networkId, "192.0.2.170", "192.0.2.171", "192.0.2.172")
		var proxy model.AuthNetworkClientResult
		fixture.call(t, http.MethodPost, "/network/auth-client", fixture.root(), &model.AuthNetworkClientArgs{
			Description: "unique exit",
			DeviceSpec:  "unique exit",
			ProxyConfig: &model.ProxyConfig{
				UniqueExit: true,
				InitialDeviceState: &model.ExtendedProxyDeviceState{
					ProxyDeviceState: model.ProxyDeviceState{
						Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
					},
				},
			},
		}, http.StatusOK, &proxy)
		if proxy.Error != nil || proxy.ClientId == nil {
			t.Fatalf("no unique-exit proxy: %+v", proxy.Error)
		}
		key := server.NewId().String()
		body := map[string]any{"client_id": *proxy.ClientId}

		first := fixture.serveKeyed(ctx, "/network/proxy/rotate-exit", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/network/proxy/rotate-exit", fixture.root(), key, body)

		rotated := decodeIdempotencyTestAnswer[model.RotateProxyExitResult](t, "/network/proxy/rotate-exit", first)
		if rotated.Error != nil || rotated.Exit == nil {
			t.Fatalf("the rotation moved nothing: %s", first.Body.String())
		}
		if rotations := idempotencyTestRotations(ctx, *proxy.ClientId); rotations != 1 {
			t.Errorf("a resent rotation moved the proxy %d times, want once", rotations)
		}
		requireResendAnsweredFirst(t, "/network/proxy/rotate-exit", first, resent)
	})
}

// A device's exit rotation resent with its key moves the exit once, and the
// resend is answered with the new exit, as for a proxy.
func TestRotateClientExitResentWithKeyRotatesOnce(t *testing.T) {
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		installIdempotencyTestUniqueExits(t, ctx, fixture.networkId, "192.0.2.180", "192.0.2.181", "192.0.2.182")
		clientId, clientJwt := fixture.mintClient(t, fixture.root(), nil)
		var set model.ClientExitResult
		fixture.call(t, http.MethodPost, "/network/client-exit", "Bearer "+clientJwt, map[string]any{}, http.StatusOK, &set)
		if set.Error != nil || set.Exit == nil {
			t.Fatalf("the device has no unique exit: %+v", set.Error)
		}
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/network/client-exit/rotate", "Bearer "+clientJwt, key, map[string]any{})
		resent := fixture.serveKeyed(ctx, "/network/client-exit/rotate", "Bearer "+clientJwt, key, map[string]any{})

		rotated := decodeIdempotencyTestAnswer[model.ClientExitResult](t, "/network/client-exit/rotate", first)
		if rotated.Error != nil || rotated.Exit == nil || rotated.Exit.ExitId == set.Exit.ExitId {
			t.Fatalf("the rotation moved nothing: %s", first.Body.String())
		}
		if rotations := idempotencyTestRotations(ctx, clientId); rotations != 1 {
			t.Errorf("a resent rotation moved the exit %d times, want once", rotations)
		}
		requireResendAnsweredFirst(t, "/network/client-exit/rotate", first, resent)
	})
}

// A share code request resent with its key mints one code.
func TestCreateShareCodeResentWithKeyMintsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		clientId, _ := fixture.mintClient(t, fixture.root(), nil)
		key := server.NewId().String()
		body := map[string]any{"client_id": clientId, "device_name": "shared"}

		first := fixture.serveKeyed(ctx, "/device/create-share-code", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/device/create-share-code", fixture.root(), key, body)

		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM device_share WHERE client_id = $1`, clientId); count != 1 {
			t.Errorf("a resent share code request minted %d codes, want one", count)
		}
		requireResendAnsweredFirst(t, "/device/create-share-code", first, resent)
	})
}

// An adopt code request, which reads no credential, resent with its key mints
// one code and secret.
func TestCreateAdoptCodeResentWithKeyMintsOneCode(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		deviceName := "adopted-" + server.NewId().String()
		key := server.NewId().String()
		body := map[string]any{"device_name": deviceName, "device_spec": "adopted"}

		first := fixture.serveKeyed(ctx, "/device/create-adopt-code", "", key, body)
		resent := fixture.serveKeyed(ctx, "/device/create-adopt-code", "", key, body)

		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM device_adopt WHERE device_name = $1`, deviceName); count != 1 {
			t.Errorf("a resent adopt code request minted %d codes, want one", count)
		}
		requireResendAnsweredFirst(t, "/device/create-adopt-code", first, resent)
	})
}

// An adoption confirmed with its key, and resent, mints the device's client
// once, and the resend is answered with its token. Before the key the resend
// was answered "Invalid code.", and the client the first copy minted was
// lost with its token.
func TestConfirmAdoptResentWithKeyAnswersTheClient(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		var adopt model.DeviceCreateAdoptCodeResult
		fixture.call(t, http.MethodPost, "/device/create-adopt-code", "", map[string]any{"device_name": "adopted", "device_spec": "adopted"}, http.StatusOK, &adopt)
		var added model.DeviceAddResult
		fixture.call(t, http.MethodPost, "/device/add", fixture.root(), map[string]any{"code": adopt.AdoptCode}, http.StatusOK, &added)
		if added.Error != nil {
			t.Fatalf("the network did not add the adopt code: %+v", added.Error)
		}
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId)
		key := server.NewId().String()
		body := map[string]any{
			"adopt_code":              adopt.AdoptCode,
			"adopt_secret":            adopt.AdoptSecret,
			"associated_network_name": fixture.networkName,
		}

		first := fixture.serveKeyed(ctx, "/device/confirm-adopt", "", key, body)
		resent := fixture.serveKeyed(ctx, "/device/confirm-adopt", "", key, body)

		confirmed := decodeIdempotencyTestAnswer[model.DeviceConfirmAdoptResult](t, "/device/confirm-adopt", first)
		if confirmed.Error != nil || confirmed.ByClientJwt == "" {
			t.Fatalf("the adoption minted nothing: %s", first.Body.String())
		}
		if after := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE network_id = $1`, fixture.networkId); after != before+1 {
			t.Errorf("a resent adoption minted %d clients, want one", after-before)
		}
		requireResendAnsweredFirst(t, "/device/confirm-adopt", first, resent)
	})
}

// A lag.dev guest session request, which reads no credential, resent with its
// key makes one guest, and the resend is answered with its token.
func TestLagSessionResentWithKeyMakesOneGuest(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		fixture := newRouteAccessDbFixture(t, ctx)
		key := server.NewId().String()

		first := fixture.serveKeyed(ctx, "/lag/session", "", key, map[string]any{})
		resent := fixture.serveKeyed(ctx, "/lag/session", "", key, map[string]any{})

		guest := decodeIdempotencyTestAnswer[controller.LagSessionResult](t, "/lag/session", first)
		if guest.Error != nil || guest.ClientId == nil || guest.ByClientJwt == "" {
			t.Fatalf("the session request made no guest: %s", first.Body.String())
		}
		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM network_client WHERE description = 'lag.dev'`); count != 1 {
			t.Errorf("a resent session request made %d guests, want one", count)
		}
		requireResendAnsweredFirst(t, "/lag/session", first, resent)
	})
}

// Lag settings whose limits let one request through and refuse the next, over
// a window no test straddles.
func idempotencyTestLagSettings() *controller.LagSettings {
	settings := controller.DefaultLagSettings()
	enabled := true
	settings.Drift.Enabled = &enabled
	settings.TrackClientLimit = 1
	settings.TrackLimitWindow = 365 * 24 * time.Hour
	settings.Drift.StartLimit = 1
	settings.Drift.StartLimitWindow = 365 * 24 * time.Hour
	return settings
}

// A track request resent with its key is answered with the first answer, and
// spends the client's track limit once. Before the key the resend spent the
// limit again, and with one track left it was refused as over the limit.
func TestLagTrackResentWithKeyAnswersTheFirst(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(idempotencyTestLagSettings())()
		fixture := newRouteAccessDbFixture(t, ctx)
		var guest controller.LagSessionResult
		fixture.call(t, http.MethodPost, "/lag/session", "", map[string]any{}, http.StatusOK, &guest)
		if guest.Error != nil || guest.ByClientJwt == "" {
			t.Fatalf("no lag.dev guest: %+v", guest.Error)
		}
		key := server.NewId().String()
		body := map[string]any{"extenders": []map[string]any{{"extender_id": server.NewId()}}}

		first := fixture.serveKeyed(ctx, "/lag/track", "Bearer "+guest.ByClientJwt, key, body)
		resent := fixture.serveKeyed(ctx, "/lag/track", "Bearer "+guest.ByClientJwt, key, body)

		requireResendAnsweredFirst(t, "/lag/track", first, resent)
	})
}

// A drift test allocation resent with its key allocates one test, and the
// resend is answered with its token.
func TestLagDriftTestResentWithKeyAllocatesOne(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(idempotencyTestLagSettings())()
		fixture := newRouteAccessDbFixture(t, ctx)
		fixture.enableEmbed(t)
		key := server.NewId().String()
		body := map[string]any{"client_ip": "198.51.100.7"}

		first := fixture.serveKeyed(ctx, "/lag/drift-test", fixture.root(), key, body)
		resent := fixture.serveKeyed(ctx, "/lag/drift-test", fixture.root(), key, body)

		allocated := decodeIdempotencyTestAnswer[controller.LagDriftTestResult](t, "/lag/drift-test", first)
		if allocated.Token == "" {
			t.Fatalf("the allocation made no test: %d %s", first.Code, first.Body.String())
		}
		if count := idempotencyTestCount(ctx, `SELECT count(*) FROM lag_drift_test WHERE network_id = $1`, fixture.networkId); count != 1 {
			t.Errorf("a resent allocation made %d drift tests, want one", count)
		}
		requireResendAnsweredFirst(t, "/lag/drift-test", first, resent)
	})
}

// A drift test start, which reads no credential but the token in its body,
// resent with its key is answered with the first answer and spends the
// caller's start limit once. Before the key, with one start left, the resend
// was refused as over the limit.
func TestLagDriftTestStartResentWithKeyAnswersTheFirst(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer controller.Testing_SetLagSettings(idempotencyTestLagSettings())()
		fixture := newRouteAccessDbFixture(t, ctx)
		fixture.enableEmbed(t)
		var allocated controller.LagDriftTestResult
		fixture.call(t, http.MethodPost, "/lag/drift-test", fixture.root(), map[string]any{"client_ip": "198.51.100.7"}, http.StatusOK, &allocated)
		if allocated.Token == "" {
			t.Fatal("no drift test to start")
		}
		key := server.NewId().String()
		body := map[string]any{"token": allocated.Token}

		first := fixture.serveKeyed(ctx, "/lag/drift-test/start", "", key, body)
		resent := fixture.serveKeyed(ctx, "/lag/drift-test/start", "", key, body)

		requireResendAnsweredFirst(t, "/lag/drift-test/start", first, resent)
	})
}

// A seedphrase sign-in resent with its key mints one session, and the resend
// is answered with its token. Before the key every copy minted a session
// against the network's session cap.
func TestAuthLoginResentWithKeyMintsOneSession(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer session.Testing_SetSessionCreationEnabled(true)()
		fixture := newRouteAccessDbFixture(t, ctx)
		var generated controller.GenerateSeedphraseResult
		fixture.call(t, http.MethodPost, "/auth/generate-seedphrase", fixture.root(), map[string]any{}, http.StatusOK, &generated)
		if generated.Error != nil || generated.Seedphrase == "" {
			t.Fatalf("no seedphrase to sign in with: %+v", generated.Error)
		}
		liveSessions := func() int64 {
			var count int64
			server.Raise(server.RedisAuth(ctx, func(ctx context.Context, r server.RedisClient) error {
				var err error
				count, err = r.ZCard(ctx, session.SessionKey(fixture.networkId, "z")).Result()
				return err
			}))
			return count
		}
		before := liveSessions()
		key := server.NewId().String()
		body := map[string]any{"seedphrase": generated.Seedphrase}

		first := fixture.serveKeyed(ctx, "/auth/login", "", key, body)
		resent := fixture.serveKeyed(ctx, "/auth/login", "", key, body)

		login := decodeIdempotencyTestAnswer[model.AuthLoginResult](t, "/auth/login", first)
		if login.Network == nil || login.Network.ByJwt == "" {
			t.Fatalf("the sign-in minted no session: %s", first.Body.String())
		}
		if after := liveSessions(); after != before+1 {
			t.Errorf("a resent sign-in minted %d sessions, want one", after-before)
		}
		requireResendAnsweredFirst(t, "/auth/login", first, resent)
	})
}

// An extender activation resent with its key probes the caller and spends
// its budgets once, and the resend is answered with the first answer. Before
// the key the resend probed again and spent the client's, the address's and
// the account's budgets again. The probe finds nothing listening on a local
// port, which refuses it at once.
// Installs a synthetic extender config (vault extender.yml) for the test, and
// returns a local port nothing listens on, whose probe is refused at once.
func installIdempotencyTestExtenderConfig(t testing.TB) int {
	t.Helper()
	rootKeySeed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := connect.ExtenderPrivateKeyFromSeed(rootKeySeed)
	if err != nil {
		t.Fatal(err)
	}
	popConfig := server.Vault.PushSimpleResource("extender.yml", []byte(strings.Join([]string{
		fmt.Sprintf("root_private_key_hex: %s", connect.ExtenderKeySeedHex(rootKeySeed)),
		"root_public_keys_hex:",
		fmt.Sprintf("  - %s", hex.EncodeToString(rootPrivateKey.Public().(ed25519.PublicKey))),
		"network_host: ur.example",
		"network_hosts:",
		"  - ur.example",
		"  - api.example",
		"api_url: https://api.example",
		"dns:",
		"  enabled: false",
	}, "\n")))
	controller.Testing_ResetExtenderConfig()
	t.Cleanup(func() {
		popConfig()
		controller.Testing_ResetExtenderConfig()
	})
	// the caller of these tests is on loopback
	t.Cleanup(controller.Testing_SetExtenderActivateAddresses(func(netip.Addr) bool { return true }))
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := closedListener.Addr().(*net.TCPAddr).Port
	closedListener.Close()
	return closedPort
}

// An extender's client of the fixture's network, and an activation of a new
// key that offers the tcp carrier on port.
func (self *routeAccessDbFixture) extenderActivation(t testing.TB, port int) (server.Id, string, map[string]any) {
	t.Helper()
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(self.ctx, self.networkId, deviceId, clientId, "extender", "extender")
	clientJwt := session.NewByJwt(self.networkId, self.userId, self.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return clientId, clientJwt, map[string]any{
		"public_key_hex": hex.EncodeToString(publicKey),
		"tcp_port":       port,
		"carriers":       []string{"tcp"},
	}
}

func TestExtenderActivateResentWithKeyProbesOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		closedPort := installIdempotencyTestExtenderConfig(t)
		fixture := newRouteAccessDbFixture(t, ctx)
		clientId, clientJwt, body := fixture.extenderActivation(t, closedPort)
		key := server.NewId().String()

		first := fixture.serveKeyedFrom(ctx, "/network/extender-activate", "Bearer "+clientJwt, key, body, "127.0.0.1:54321", "api-v4.example")
		resent := fixture.serveKeyedFrom(ctx, "/network/extender-activate", "Bearer "+clientJwt, key, body, "127.0.0.1:54321", "api-v4.example")

		activation := decodeIdempotencyTestAnswer[controller.ExtenderActivateResult](t, "/network/extender-activate", first)
		if activation.Activated || activation.Error == "" {
			t.Fatalf("the probe of a closed port was not refused: %s", first.Body.String())
		}
		if attempts := idempotencyTestCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1`, clientId); attempts != 1 {
			t.Errorf("a resent activation spent the client's budget %d times, want once", attempts)
		}
		requireResendAnsweredFirst(t, "/network/extender-activate", first, resent)
	})
}
