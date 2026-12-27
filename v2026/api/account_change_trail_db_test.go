package api

// The account change trail (model/account_change_trail.go) through the router
// the API serves: each change of an account setting is recorded once, with the
// credential and the client that made it.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/solana-foundation/solana-go/v2"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The app admin routes that change the account, and what each records.
var accountChangeRoutes = map[string][]model.AccountChange{
	"POST /network/ranking-visibility":           {model.AccountChangeRankingVisibility},
	"POST /network/points-ranking-visibility":    {model.AccountChangePointsRankingVisibility},
	"POST /network/emoji":                        {model.AccountChangeEmojiTag},
	"POST /network/block-location":               {model.AccountChangeLocationBlocked},
	"POST /network/unblock-location":             {model.AccountChangeLocationUnblocked},
	"POST /preferences/set-preferences":          {model.AccountChangeProductUpdatesEmail},
	"POST /preferences/set-epoch-earnings-email": {model.AccountChangeEpochEarningsEmail},
	"POST /stripe/payment-intent":                {model.AccountChangeStripePurchaseStarted},
	"POST /stripe/customer-portal":               {model.AccountChangeBillingPortalOpened},
	"POST /subscription/stripe/payment-sheet":    {model.AccountChangeStripePurchaseStarted},
	"POST /subscription/stripe/trial-answer":     {model.AccountChangeStripePurchaseStarted},
	"POST /pay/gift/gamma-intent":                {model.AccountChangeGammaPurchaseStarted},
	"POST /pay/gamma/intent":                     {model.AccountChangeGammaPurchaseStarted},
	"POST /account/wallet":                       {model.AccountChangeWalletAdded},
	"POST /account/wallets/remove":               {model.AccountChangeWalletRemoved},
	"POST /account/wallets/verify-seeker":        {model.AccountChangeWalletSeekerHolder},
	"GET /account/unlink-referral-network":       {model.AccountChangeReferrer},
	"POST /account/set-referral":                 {model.AccountChangeReferrer},
	"POST /account/change-name":                  {model.AccountChangeNetworkName},
	"POST /account/claim-name":                   {model.AccountChangeNetworkName},
}

// The app admin routes that record nothing here, and why.
var accountChangeExemptRoutes = map[string]string{
	"GET /network/clients":        "a read",
	"GET /network/user":           "a read",
	"GET /pay/gift/gamma-orders":  "a read",
	"GET /account/payout-wallet":  "a read",
	"GET /account/wallets":        "a read",
	"GET /account/payments":       "a read",
	"GET /account/balance-codes":  "a read",
	"POST /account/payout-wallet": "ended: it answers every caller with a refusal",
}

// Every app admin route, the ones a client token reaches on an ordinary
// network, records the change it makes or is named as making none. A route
// added later fails here until it is placed.
func TestEveryAppAdminRouteRecordsItsChangeOrMakesNone(t *testing.T) {
	served := map[string]bool{}
	for _, route := range Routes() {
		if routeAccessFor(route) != routeAccessAppAdmin {
			continue
		}
		key := routeAccessKey(route)
		served[key] = true
		_, exempt := accountChangeExemptRoutes[key]
		if records := 0 < len(accountChangeRoutes[key]); records == exempt {
			t.Errorf("%s: recorded = %t, exempt = %t; want exactly one", key, records, exempt)
		}
	}
	for key := range accountChangeRoutes {
		if !served[key] {
			t.Errorf("%s is no app admin route", key)
		}
	}
	for key := range accountChangeExemptRoutes {
		if !served[key] {
			t.Errorf("%s is no app admin route", key)
		}
	}
}

// A record as an investigation reads it, by its stored fields.
type accountChangeTestRecord struct {
	Change    string `json:"change"`
	SubjectId string `json:"subject_id"`
	Previous  string `json:"previous"`
	New       string `json:"new"`
	Actor     *struct {
		Credential string     `json:"credential"`
		UserId     *server.Id `json:"user_id"`
		ClientId   *server.Id `json:"client_id"`
	} `json:"actor"`
	details string
}

// The network's records, oldest first.
func accountChangeTestRecords(t testing.TB, ctx context.Context, networkId server.Id) []*accountChangeTestRecord {
	t.Helper()
	records := []*accountChangeTestRecord{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT event_details FROM audit_network_event WHERE network_id = $1 AND event_type = 'account_changed' ORDER BY event_time, event_id`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				record := &accountChangeTestRecord{}
				server.Raise(result.Scan(&record.details))
				server.Raise(json.Unmarshal([]byte(record.details), record))
				records = append(records, record)
			}
		})
	})
	return records
}

// accountChangeTestNew runs the request and returns the records it made.
func accountChangeTestNew(t testing.TB, self *routeAccessDbFixture, request func()) []*accountChangeTestRecord {
	t.Helper()
	before := len(accountChangeTestRecords(t, self.ctx, self.networkId))
	request()
	return accountChangeTestRecords(t, self.ctx, self.networkId)[before:]
}

// The changes a device's client token makes, through their routes: each makes
// one record that names the client, the same request again makes none, and no
// record holds a wallet address or an email address.
func TestAccountChangesRecordTheClientThatMadeThem(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		model.GetOrCreateNetworkReferralCode(ctx, self.networkId)
		clientId, clientToken := self.mintClient(t, self.root(), nil)
		client := "Bearer " + clientToken
		referrer := newReferralIdsTestNetwork(t, ctx, "trailreferrer")
		referralCode := model.GetNetworkReferralCode(ctx, referrer.networkId).ReferralCode
		walletAddress := solana.NewWallet().PublicKey().String()
		locationId := server.NewId()
		name := "trail" + strings.ReplaceAll(server.NewId().String(), "-", "")[:16]

		var wallet model.CreateAccountWalletResult
		walletBody := map[string]any{"blockchain": "SOL", "wallet_address": walletAddress, "default_token_type": "USDC"}
		added := accountChangeTestNew(t, self, func() {
			self.call(t, http.MethodPost, "/account/wallet", client, walletBody, http.StatusOK, &wallet)
			self.call(t, http.MethodPost, "/account/wallet", client, walletBody, http.StatusOK, nil)
		})
		if len(added) != 1 || added[0].Change != "wallet_added" || added[0].SubjectId != wallet.WalletId.String() {
			t.Fatalf("adding a wallet twice made the records %+v, want one of wallet %s", added, wallet.WalletId)
		}

		for _, c := range []struct {
			method string
			path   string
			body   any
			change string
			// "" when the record leaves it out
			previous string
			value    string
		}{
			{http.MethodPost, "/account/wallets/remove", map[string]any{"wallet_id": wallet.WalletId.String()}, "wallet_removed", "", ""},
			{http.MethodPost, "/account/set-referral", map[string]any{"referral_code": referralCode}, "referrer", "", referrer.networkId.String()},
			{http.MethodGet, "/account/unlink-referral-network", nil, "referrer", referrer.networkId.String(), ""},
			{http.MethodPost, "/account/change-name", map[string]any{"network_name": name}, "network_name", self.networkName, name},
			{http.MethodPost, "/network/ranking-visibility", map[string]any{"is_public": true}, "ranking_visibility", "", "on"},
			{http.MethodPost, "/network/points-ranking-visibility", map[string]any{"public": true}, "points_ranking_visibility", "", "on"},
			{http.MethodPost, "/network/block-location", map[string]any{"location_id": locationId}, "location_blocked", "", ""},
			{http.MethodPost, "/network/unblock-location", map[string]any{"location_id": locationId}, "location_unblocked", "", ""},
			{http.MethodPost, "/preferences/set-preferences", map[string]any{"product_updates": true}, "product_updates_email", "off", "on"},
			{http.MethodPost, "/preferences/set-epoch-earnings-email", map[string]any{"epoch_earnings_email": false}, "epoch_earnings_email", "", "off"},
		} {
			records := accountChangeTestNew(t, self, func() {
				self.call(t, c.method, c.path, client, c.body, http.StatusOK, nil)
				self.call(t, c.method, c.path, client, c.body, http.StatusOK, nil)
			})
			if len(records) != 1 {
				t.Errorf("%s sent twice made %d records, want 1", c.path, len(records))
				continue
			}
			if record := records[0]; record.Change != c.change || record.Previous != c.previous || record.New != c.value {
				t.Errorf("%s recorded %s, want %s from %q to %q", c.path, record.details, c.change, c.previous, c.value)
			}
		}

		for _, record := range accountChangeTestRecords(t, ctx, self.networkId) {
			if record.Change == "api_key_created" {
				// the fixture's, with the root token
				continue
			}
			if record.Actor == nil || record.Actor.Credential != "device" || record.Actor.ClientId == nil || *record.Actor.ClientId != clientId {
				t.Errorf("the record %s does not name the client %s", record.details, clientId)
			}
			if strings.Contains(record.details, walletAddress) || strings.Contains(record.details, "@") {
				t.Errorf("the record %s holds an address", record.details)
			}
		}
	})
}

// The network's own credentials: an API key's creation, caps and revoke name
// the sign-in, a change made with an API key names the key's credential, and
// no record holds a key.
func TestApiKeyChangesRecordTheCredentialThatMadeThem(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)

		var created model.CreateApiKeyResult
		self.call(t, http.MethodPost, "/account/api-key", self.root(), map[string]any{"name": "agent"}, http.StatusOK, &created)
		self.call(t, http.MethodPost, "/account/api-key/policy", self.root(), map[string]any{"id": created.Id, "policy": map[string]any{"payment_cap_usd": 1}}, http.StatusOK, nil)
		self.call(t, http.MethodPost, "/account/api-key/revoke", self.root(), map[string]any{"id": created.Id}, http.StatusOK, nil)
		self.call(t, http.MethodPost, "/account/api-key/revoke", self.root(), map[string]any{"id": created.Id}, http.StatusOK, nil)
		self.call(t, http.MethodPost, "/account/api-key/remove", self.root(), map[string]any{"id": created.Id}, http.StatusOK, nil)
		self.call(t, http.MethodPost, "/network/ranking-visibility", self.key(), map[string]any{"is_public": true}, http.StatusOK, nil)

		changes := []string{}
		for _, record := range accountChangeTestRecords(t, ctx, self.networkId) {
			credential := ""
			if record.Actor != nil {
				credential = record.Actor.Credential
			}
			changes = append(changes, record.Change+" "+credential)
			if strings.Contains(record.details, created.ApiKey) || strings.Contains(record.details, self.apiKey) {
				t.Errorf("a %s record holds an API key", record.Change)
			}
		}
		want := []string{
			// the fixture's
			"api_key_created sign_in",
			"api_key_created sign_in",
			"api_key_policy sign_in",
			"api_key_revoked sign_in",
			"api_key_deleted sign_in",
			"ranking_visibility api_key",
		}
		if strings.Join(changes, "\n") != strings.Join(want, "\n") {
			t.Fatalf("the records are\n%s\nwant\n%s", strings.Join(changes, "\n"), strings.Join(want, "\n"))
		}
	})
}
