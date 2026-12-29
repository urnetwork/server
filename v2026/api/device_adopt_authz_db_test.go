package api

// An adopted device's client token through the router the API serves, against
// the database, on an ordinary network (no Embed plan): it uses the network and
// administers neither the network nor the account, and neither does a client it
// creates or a token it renews (model/device_adopt_lineage.go, AUTHZ1.md §14).

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// A device adopted into the fixture's network, with every credential that
// comes from its adoption.
type adoptedDeviceTokens struct {
	adoptCode string
	clientId  server.Id
	// by what the credential is
	tokens map[string]string
}

// adoptDevice adopts a device into the network as the apps' API does: the
// device makes a code, the network adds it with its root token, and the device
// confirms and receives its client token. The device then renews its token and
// creates a client of its own.
func (self *routeAccessDbFixture) adoptDevice(t testing.TB) *adoptedDeviceTokens {
	t.Helper()
	if model.NetworkRefusesClientAdmin(self.ctx, self.networkId) {
		t.Fatal("the network is not an ordinary one")
	}
	var created model.DeviceCreateAdoptCodeResult
	self.call(t, http.MethodPost, "/device/create-adopt-code", "", map[string]any{"device_name": "synthetic device", "device_spec": "synthetic"}, http.StatusOK, &created)
	if created.Error != nil || created.AdoptCode == "" || created.AdoptSecret == "" {
		t.Fatalf("create-adopt-code = %+v", created.Error)
	}
	var added model.DeviceAddResult
	self.call(t, http.MethodPost, "/device/add", self.root(), map[string]any{"code": created.AdoptCode}, http.StatusOK, &added)
	if added.Error != nil {
		t.Fatalf("device/add = %+v", added.Error)
	}
	var confirmed model.DeviceConfirmAdoptResult
	self.call(t, http.MethodPost, "/device/confirm-adopt", "", map[string]any{
		"adopt_code":              created.AdoptCode,
		"adopt_secret":            created.AdoptSecret,
		"associated_network_name": self.networkName,
	}, http.StatusOK, &confirmed)
	if confirmed.Error != nil || confirmed.ByClientJwt == "" {
		t.Fatalf("confirm-adopt = %+v", confirmed.Error)
	}

	clientId := routeAccessTokenClientId(t, self, confirmed.ByClientJwt)
	device := &adoptedDeviceTokens{
		adoptCode: created.AdoptCode,
		clientId:  clientId,
		tokens: map[string]string{
			"the adopted device's token":         confirmed.ByClientJwt,
			"the adopted device's renewed token": self.refreshClient(t, confirmed.ByClientJwt),
		},
	}
	childClientId, childToken := self.mintClient(t, "Bearer "+confirmed.ByClientJwt, &clientId)
	device.tokens["the adopted device's child's token"] = childToken
	device.tokens["the adopted device's child's renewed token"] = self.refreshClient(t, childToken)
	_, grandchildToken := self.mintClient(t, "Bearer "+childToken, &childClientId)
	device.tokens["the adopted device's grandchild's token"] = grandchildToken
	return device
}

// refreshClient renews the client token with GET /auth/refresh.
func (self *routeAccessDbFixture) refreshClient(t testing.TB, clientToken string) string {
	t.Helper()
	var refreshed struct {
		ByJwt string `json:"by_jwt"`
	}
	self.call(t, http.MethodGet, "/auth/refresh", "Bearer "+clientToken, nil, http.StatusOK, &refreshed)
	if refreshed.ByJwt == "" {
		t.Fatal("the refresh returned no token")
	}
	return refreshed.ByJwt
}

func routeAccessTokenClientId(t testing.TB, self *routeAccessDbFixture, clientToken string) server.Id {
	t.Helper()
	byJwt, err := session.ParseByJwtUnverified(self.ctx, clientToken)
	if err != nil || byJwt.ClientId == nil {
		t.Fatalf("the client token does not parse as one: %v", err)
	}
	return *byJwt.ClientId
}

// requireRefusedByTheGate requires the client token gate's 403 for the request.
func requireRefusedByTheGate(t testing.TB, self *routeAccessDbFixture, what string, clientToken string, method string, path string, body any) {
	t.Helper()
	w := self.serve(method, path, "Bearer "+clientToken, body)
	if w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != router.ClientCredentialRefusedMessage {
		t.Errorf("%s %s with %s: status = %d body = %q, want 403 refused", method, path, what, w.Code, w.Body.String())
	}
}

// Every admin route and every own client payout route the API serves refuses
// every credential that comes from an adoption, and changes nothing, on a
// network that serves its own app's client tokens there. The device keeps the
// routes that use the network: it renewed its token and created its clients.
func TestRealAdoptedClientTokenIsRefusedOnEveryAdminRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		_, appToken := self.mintClient(t, self.root(), nil)
		device := self.adoptDevice(t)

		for _, clientToken := range device.tokens {
			requireEmbedClientTokenRefused(t, self, clientToken, device.clientId)
		}
		// another api process, with nothing cached
		model.Testing_ClearDeviceAdoptLineageCache()
		for what, clientToken := range device.tokens {
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodGet, "/network/user", nil)
		}

		// the network's own app keeps the app admin routes, as before
		self.call(t, http.MethodGet, "/network/clients", "Bearer "+appToken, nil, http.StatusOK, nil)
		self.call(t, http.MethodGet, "/sn/wallet", "Bearer "+appToken, nil, http.StatusOK, nil)
	})
}

// An adoption confirmed before its client was recorded is refused too, with no
// change to its data, also once the device renames itself and takes a new
// token under another description and spec. A client the network opened after
// the code expired is served.
func TestRealClientTokenOfAnEarlierAdoptionIsRefusedOnEveryAdminRoute(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		device := self.adoptDevice(t)
		laterClientId, laterToken := self.mintClient(t, self.root(), nil)

		// the rows as an earlier release left them
		var deviceId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE device_adopt SET device_id = NULL, client_id = NULL WHERE owner_network_id = $1`, self.networkId))
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_client SET create_time = create_time + $2::interval WHERE client_id = $1`,
				laterClientId,
				2*model.AdoptCodeExpireTimeout,
			))
			server.Raise(tx.QueryRow(ctx, `SELECT device_id FROM network_client WHERE client_id = $1`, device.clientId).Scan(&deviceId))
		})
		model.Testing_ClearDeviceAdoptLineageCache()

		client := "Bearer " + device.tokens["the adopted device's token"]
		self.call(t, http.MethodPost, "/device/set-name", client, map[string]any{"device_id": deviceId, "device_name": "renamed"}, http.StatusOK, nil)
		var reissued model.AuthNetworkClientResult
		self.call(t, http.MethodPost, "/network/auth-client", client, map[string]any{"client_id": device.clientId, "description": "renamed", "device_spec": "renamed"}, http.StatusOK, &reissued)
		if reissued.Error != nil || reissued.ByClientJwt == nil {
			t.Fatalf("the device's own reissue = %+v", reissued.Error)
		}
		device.tokens["the renamed device's reissued token"] = *reissued.ByClientJwt

		for _, clientToken := range device.tokens {
			requireEmbedClientTokenRefused(t, self, clientToken, device.clientId)
		}
		self.call(t, http.MethodGet, "/network/clients", "Bearer "+laterToken, nil, http.StatusOK, nil)
	})
}

// Removing the association of an adopted device leaves its client on the
// network, and leaves it refused.
func TestRemovingAnAdoptionsAssociationKeepsItsClientRefused(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		device := self.adoptDevice(t)

		var removed model.DeviceRemoveAssociationResult
		self.call(t, http.MethodPost, "/device/remove-association", self.root(), map[string]any{"code": device.adoptCode}, http.StatusOK, &removed)
		if removed.Error != nil {
			t.Fatalf("remove-association = %+v", removed.Error)
		}
		model.Testing_ClearDeviceAdoptLineageCache()
		for what, clientToken := range device.tokens {
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodGet, "/network/clients", nil)
		}
	})
}

// The network's wallets: an adopted device adds none, removes none and reads
// none, with requests the network's own credential is served.
func TestAnAdoptedDeviceCannotReachTheNetworksWallets(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		device := self.adoptDevice(t)

		walletBody := func() map[string]any {
			return map[string]any{"blockchain": "SOL", "wallet_address": solana.NewWallet().PublicKey().String(), "default_token_type": "USDC"}
		}
		var wallet model.CreateAccountWalletResult
		self.call(t, http.MethodPost, "/account/wallet", self.root(), walletBody(), http.StatusOK, &wallet)
		activeWalletIds := func() []server.Id {
			var wallets model.GetAccountWalletsResult
			self.call(t, http.MethodGet, "/account/wallets", self.root(), nil, http.StatusOK, &wallets)
			walletIds := []server.Id{}
			for _, accountWallet := range wallets.Wallets {
				walletIds = append(walletIds, accountWallet.WalletId)
			}
			return walletIds
		}

		for what, clientToken := range device.tokens {
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/wallet", walletBody())
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/payout-wallet", map[string]any{"wallet_id": wallet.WalletId})
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodGet, "/account/payout-wallet", nil)
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodGet, "/account/wallets", nil)
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/wallets/remove", map[string]any{"wallet_id": wallet.WalletId.String()})
		}
		if walletIds := activeWalletIds(); !slices.Equal(walletIds, []server.Id{wallet.WalletId}) {
			t.Fatalf("the network's wallets are %v, want only the one it added, %s", walletIds, wallet.WalletId)
		}
	})
}

// The network's name and its referrer: an adopted device changes neither, with
// requests the network's own credential is served.
func TestAnAdoptedDeviceCannotRenameOrReferTheNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		device := self.adoptDevice(t)
		model.CreateNetworkReferralCode(ctx, self.networkId)
		referrer := newReferralIdsTestNetwork(t, ctx, "adoptreferrer")
		referralCode := model.GetNetworkReferralCode(ctx, referrer.networkId).ReferralCode

		before := self.snapshot(t)
		for what, clientToken := range device.tokens {
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/change-name", map[string]any{"network_name": self.networkName + "x"})
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/claim-name", map[string]any{"network_name": self.networkName + "y"})
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodPost, "/account/set-referral", map[string]any{"referral_code": referralCode})
			requireRefusedByTheGate(t, self, what, clientToken, http.MethodGet, "/account/unlink-referral-network", nil)
		}
		requireRouteAccessSnapshot(t, before, self.snapshot(t), "an adopted device")

		// the same requests, from the network itself
		var set struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		self.call(t, http.MethodPost, "/account/set-referral", self.root(), map[string]any{"referral_code": referralCode}, http.StatusOK, &set)
		if set.Error != nil {
			t.Fatalf("the network's own set-referral = %+v", set.Error)
		}
	})
}

// What the network pays with: its Stripe customer and its Gamma deposit. No
// handler of theirs runs for an adopted device, and each runs for the network.
func TestAnAdoptedDeviceCannotReachTheNetworksBilling(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		device := self.adoptDevice(t)
		keys := []string{
			"POST /stripe/customer-portal",
			"POST /stripe/payment-intent",
			"POST /subscription/stripe/payment-sheet",
			"POST /subscription/stripe/trial-answer",
			"POST /pay/gamma/intent",
			"POST /pay/gift/gamma-intent",
			"GET /pay/gift/gamma-orders",
			"GET /account/payments",
			"GET /account/balance-codes",
		}
		requests := routeAccessAdminRequests(self, device.clientId)
		reached := newPayRouteReached(t, ctx, keys)
		for _, key := range keys {
			request, ok := requests[key]
			if !ok {
				t.Fatalf("%s has no request in routeAccessAdminRequests", key)
			}
			for what, clientToken := range device.tokens {
				if w, ran := reached.serve(key, request, "Bearer "+clientToken); ran || w.Code != http.StatusForbidden {
					t.Errorf("%s with %s: status = %d, handler ran = %t; want 403 before the handler", key, what, w.Code, ran)
				}
			}
			if w, ran := reached.serve(key, request, self.root()); !ran || w.Code != http.StatusOK {
				t.Errorf("%s with the root token: status = %d, handler ran = %t; want the handler", key, w.Code, ran)
			}
		}
	})
}

// The account's product-updates address is the network admin's: an adopted
// device reads the preferences without it.
func TestPreferencesOmitsTheEmailForAnAdoptedDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		self := newRouteAccessDbFixture(t, ctx)
		preferencesEmbedTestAddress(t, self)
		_, appToken := self.mintClient(t, self.root(), nil)
		device := self.adoptDevice(t)

		for what, clientToken := range device.tokens {
			preferences, body := preferencesEmbedTestRead(t, self, "Bearer "+clientToken)
			state := preferences.ProductUpdatesEmail
			if !preferences.ProductUpdates || state == nil || state.Email != "" || state.ConfirmSentAt != "" || strings.Contains(string(body), preferencesEmbedTestEmail) {
				t.Errorf("%s reads %s, want the tick and no address", what, body)
			}
		}
		preferencesEmbedTestRequireAddress(t, self, "the network's own app", "Bearer "+appToken)
		preferencesEmbedTestRequireAddress(t, self, "the root token", self.root())
	})
}
