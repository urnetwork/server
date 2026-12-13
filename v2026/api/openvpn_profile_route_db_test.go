package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/proxy/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
)

// The OpenVPN profile routes through the router, with the network
// credential: each answer is sent with no-store, since one can hold a
// profile's keys, and a client that is not a hosted proxy is refused in the
// body. A body that is not JSON is a 400 and no credential a 401. A client
// token's 403 is TestRealClientTokenIsRefusedOnEveryNetworkRoute; what the
// calls do is the model's tests (network_client_proxy_openvpn_model_test.go).
func TestOpenVpnProfileRoutesServeTheNetworkCredential(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		self := newRouteAccessDbFixture(t, ctx)
		clientId, _ := self.mintClient(t, self.root(), nil)

		for _, path := range []string{"/network/proxy/openvpn-profile", "/network/proxy/openvpn-profile/revoke"} {
			for _, credential := range []string{self.root(), self.key()} {
				w := self.serve(http.MethodPost, path, credential, map[string]any{"client_id": clientId})
				if w.Code != http.StatusOK {
					t.Fatalf("%s: status = %d: %s", path, w.Code, w.Body.String())
				}
				if cacheControl := w.Header().Get("Cache-Control"); cacheControl != "no-store" {
					t.Fatalf("%s: Cache-Control = %q", path, cacheControl)
				}
				var result struct {
					Error *struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
					t.Fatalf("%s: %s: %s", path, err, w.Body.String())
				}
				if result.Error == nil || result.Error.Message != "Not a proxy of this network." {
					t.Fatalf("%s: body = %s", path, w.Body.String())
				}
			}

			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"client_id":`))
			r.RemoteAddr = "198.51.100.42:4000"
			r.Header.Set("Authorization", self.root())
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			self.router.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: a body that is not JSON: status = %d: %s", path, w.Code, w.Body.String())
			}

			if w := self.serve(http.MethodPost, path, "", map[string]any{"client_id": clientId}); w.Code != http.StatusUnauthorized {
				t.Fatalf("%s: no credential: status = %d: %s", path, w.Code, w.Body.String())
			}
		}
	})
}

const openVpnProfilePath = "/network/proxy/openvpn-profile"

// Creates a proxy with its first profile on one synthetic, capable host.
func newOpenVpnRouteProxy(t testing.TB, ctx context.Context) (*routeAccessDbFixture, *model.ProxyConfigResult) {
	t.Helper()
	start := time.Now().Add(-time.Hour)
	end := start.Add(24 * time.Hour)
	caCert, caKey, err := proxy.GenerateOpenVpnCa("OpenVPN route test CA", start, end)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey, err := proxy.IssueOpenVpnServerCertificate(caCert, caKey, start, end)
	if err != nil {
		t.Fatal(err)
	}
	cryptKey, err := proxy.GenerateOpenVpnTlsCryptV2ServerKey()
	if err != nil {
		t.Fatal(err)
	}
	config, issuerConfig, err := model.OpenVpnVaultFiles(caCert, caKey, serverCert, serverKey, cryptKey.Pem())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Vault.PushSimpleResource("openvpn.yml", config))
	t.Cleanup(server.Vault.PushSimpleResource("openvpn_issuer.yml", issuerConfig))
	loadConfig := model.LoadServerProxyConfig
	hostConfig := loadConfig()
	hostConfig.Hosts = map[string]map[string]map[string]int{
		"proxy.example": {"test": {"http": 18080, "https": 18443, "api": 18444, model.ProxyOpenVpnService: 11194}},
	}
	model.LoadServerProxyConfig = func() model.ServerProxyConfig { return hostConfig }
	t.Cleanup(func() { model.LoadServerProxyConfig = loadConfig })
	model.Testing_AnnounceProxyOpenVpnCapability(ctx, time.Hour)
	t.Cleanup(model.Testing_SetEnforceFeatures(false))
	t.Cleanup(model.Testing_LiftProxyClientLimits())
	fixture := newRouteAccessDbFixture(t, ctx)
	var created model.AuthNetworkClientResult
	fixture.call(t, http.MethodPost, "/network/auth-client", fixture.root(), &model.AuthNetworkClientArgs{
		Description: "proxy",
		DeviceSpec:  "OpenVPN route test",
		ProxyConfig: &model.ProxyConfig{
			EnableOpenVpn: true,
			InitialDeviceState: &model.ExtendedProxyDeviceState{
				ProxyDeviceState: model.ProxyDeviceState{
					Location: &sdk.ConnectLocation{ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true}},
				},
			},
		},
	}, http.StatusOK, &created)
	if created.ProxyConfigResult == nil || created.ProxyConfigResult.OpenVpnProfile == nil {
		t.Fatalf("no initial profile: %+v", created.Error)
	}
	return fixture, created.ProxyConfigResult
}

// Runs a repeat while the handler writes its answer, after its transaction
// committed but before the gate can record the response.
type openVpnProfileWriteObserver struct {
	http.ResponseWriter
	onWrite func()
}

func (self *openVpnProfileWriteObserver) Write(body []byte) (int, error) {
	self.onWrite()
	return self.ResponseWriter.Write(body)
}

// A lost reply still yields the exact same .ovpn file after the profile is
// committed. The repeat arrives before the first HTTP writer returns.
func TestOpenVpnProfileCommitKeepsTheDownloadForItsRetry(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f, created := newOpenVpnRouteProxy(t, ctx)
		key := server.NewId().String()
		args := model.ProxyOpenVpnProfileArgs{ClientId: created.ClientId, RevokePrevious: true}
		before := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_change WHERE proxy_id = $1`, created.ProxyId)
		first := httptest.NewRecorder()
		var repeat *httptest.ResponseRecorder
		f.router.ServeHTTP(&openVpnProfileWriteObserver{
			ResponseWriter: first,
			onWrite: func() {
				ended := router.Testing_WithIdempotencyNow(ctx, func() time.Time { return time.Now().Add(time.Hour) })
				repeat = f.serveKeyed(ended, openVpnProfilePath, f.root(), key, args)
			},
		}, idempotencyTestRequest(ctx, openVpnProfilePath, f.root(), key, args))
		var made model.ProxyOpenVpnProfileResult
		if err := json.Unmarshal(first.Body.Bytes(), &made); err != nil || made.OpenVpnProfile == nil || made.OpenVpnProfile.Ovpn == "" {
			t.Fatalf("no replacement download, status %d, error %v", first.Code, made.Error)
		}
		if repeat == nil {
			t.Fatal("no response write")
		}
		for _, copy := range []*httptest.ResponseRecorder{repeat, f.serveKeyed(ctx, openVpnProfilePath, f.root(), key, args)} {
			if copy.Code != http.StatusOK || !bytes.Equal(copy.Body.Bytes(), first.Body.Bytes()) ||
				copy.Header().Get(router.IdempotentReplayedHeader) != "true" || copy.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("retry lost the committed download or its headers: status %d, replay %q, cache %q",
					copy.Code, copy.Header().Get(router.IdempotentReplayedHeader), copy.Header().Get("Cache-Control"))
			}
		}
		args.Transport = "tcp"
		other := f.serveKeyed(ctx, openVpnProfilePath, f.root(), key, args)
		if other.Code != http.StatusUnprocessableEntity || !strings.Contains(other.Body.String(), router.IdempotencyErrorCodeKeyReused) {
			t.Errorf("same key and another transport: status %d", other.Code)
		}
		current := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND profile_id = $2 AND expire_time IS NULL`, created.ProxyId, made.OpenVpnProfile.ProfileId)
		after := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_change WHERE proxy_id = $1`, created.ProxyId)
		if current != 1 || after != before+1 {
			t.Errorf("current rows matching the download %d, changes %d", current, after-before)
		}
	})
}

// A stalled copy can resume in the winner's rate-limit bucket or in one of
// its own. Neither its refusal nor a second rotation can supersede the winner.
func TestOpenVpnProfileCopyTakenOverKeepsTheWinningProfile(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f, created := newOpenVpnRouteProxy(t, ctx)
		args := model.ProxyOpenVpnProfileArgs{ClientId: created.ClientId, RevokePrevious: true}
		now := server.NowUtc()
		settings := router.DefaultDurableCredentialIdempotencySettings()
		settings.PendingWaitTimeout = 0
		for _, staleClockOffset := range []time.Duration{0, 2 * time.Minute} {
			key := server.NewId().String()
			before := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_change WHERE proxy_id = $1`, created.ProxyId)
			var pending, winner *httptest.ResponseRecorder
			firstClockRead := true
			restore := model.Testing_SetProxyOpenVpnNow(func() time.Time {
				if firstClockRead {
					firstClockRead = false
					pending = f.serveKeyed(router.Testing_WithIdempotencySettings(ctx, settings, nil), openVpnProfilePath, f.root(), key, args)
					ended := router.Testing_WithIdempotencyNow(ctx, func() time.Time { return time.Now().Add(time.Hour) })
					winner = f.serveKeyed(ended, openVpnProfilePath, f.root(), key, args)
					return now.Add(staleClockOffset)
				}
				return now
			})
			first := f.serveKeyed(ctx, openVpnProfilePath, f.root(), key, args)
			restore()
			if pending == nil || pending.Code != http.StatusConflict || !strings.Contains(pending.Body.String(), router.IdempotencyErrorCodeInProgress) {
				t.Fatal("the copy during the live claim did not receive in-progress")
			}
			var made model.ProxyOpenVpnProfileResult
			if winner == nil || winner.Code != http.StatusOK || json.Unmarshal(winner.Body.Bytes(), &made) != nil || made.OpenVpnProfile == nil {
				t.Fatal("the copy taking over the claim did not get a replacement")
			}
			replay := f.serveKeyed(ctx, openVpnProfilePath, f.root(), key, args)
			if first.Code < 500 || replay.Code != http.StatusOK || !bytes.Equal(winner.Body.Bytes(), replay.Body.Bytes()) {
				t.Errorf("stale clock offset %v: stalled copy status %d, replay status %d or wrong download", staleClockOffset, first.Code, replay.Code)
			}
			current := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND profile_id = $2 AND expire_time IS NULL`, created.ProxyId, made.OpenVpnProfile.ProfileId)
			after := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_change WHERE proxy_id = $1`, created.ProxyId)
			if current != 1 || after != before+1 {
				t.Errorf("stale clock offset %v: current rows matching the winner %d, changes %d", staleClockOffset, current, after-before)
			}
			now = now.Add(4 * time.Minute)
		}
	})
}

// Two independent rotations pass the minute limit in different buckets and
// meet at the proxy's row lock. Both downloads must match the two live rows.
func TestOpenVpnProfilesMadeTogetherKeepOneCurrentAndOnePrevious(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f, created := newOpenVpnRouteProxy(t, ctx)
		defer model.Testing_SetProxyOpenVpnNow(groupBTestMinuteClock())()
		args := model.ProxyOpenVpnProfileArgs{ClientId: created.ClientId}
		for _, c := range groupBTestKeyCases {
			keys := c.keys()
			var answers [2]*httptest.ResponseRecorder
			groupBTestRunTogether(t, ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `SELECT proxy_id FROM proxy_client WHERE proxy_id = $1 FOR UPDATE`, created.ProxyId))
			}, groupBTestCopies(&answers, func(i int) *httptest.ResponseRecorder {
				return f.serveKeyed(ctx, openVpnProfilePath, f.root(), keys[i], args)
			})...)
			var profileIds []server.Id
			for _, answer := range answers {
				var made model.ProxyOpenVpnProfileResult
				if answer.Code != http.StatusOK || json.Unmarshal(answer.Body.Bytes(), &made) != nil || made.OpenVpnProfile == nil {
					t.Fatalf("%s: rotation failed with status %d and error %+v", c.name, answer.Code, made.Error)
				}
				profileIds = append(profileIds, made.OpenVpnProfile.ProfileId)
			}
			live := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_openvpn_profile WHERE proxy_id = $1`, created.ProxyId)
			answered := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND profile_id IN ($2, $3)`, created.ProxyId, profileIds[0], profileIds[1])
			current := idempotencyTestCount(ctx, `SELECT count(*) FROM proxy_client_openvpn_profile WHERE proxy_id = $1 AND expire_time IS NULL`, created.ProxyId)
			if live != 2 || answered != 2 || current != 1 {
				t.Errorf("%s: rows %d, matching downloads %d, current %d", c.name, live, answered, current)
			}
		}
	})
}
