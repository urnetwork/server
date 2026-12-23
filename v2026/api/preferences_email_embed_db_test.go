package api

// GET /preferences through the router the API serves, against the database:
// the product-updates address of a network with no email login is the network
// admin's, so a client token of an Embed network, held by a third party's app
// users, reads none (owner decision 2026-12-15).

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const preferencesEmbedTestEmail = "embed-owner@example.com"

// Gives the fixture's network an admin with no email login and a live
// product-updates address whose confirmation email went out, as the Settings
// row records one.
func preferencesEmbedTestAddress(t testing.TB, self *routeAccessDbFixture) {
	t.Helper()
	ctx := self.ctx
	server.Tx(ctx, func(tx server.PgTx) {
		// the admin signs in with no email, as with a seed phrase or a wallet
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = NULL WHERE user_id = $1`, self.userId))
	})
	if model.NetworkHasEmailLogin(ctx, self.networkId) {
		t.Fatal("the network still has an email login")
	}
	now := server.NowUtc()
	consentId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		model.RecordProductUpdatesEmailConsentInTx(tx, ctx, &model.ProductUpdatesEmail{
			ConsentId:          consentId,
			NetworkId:          self.networkId,
			Email:              preferencesEmbedTestEmail,
			ConsentTime:        now,
			ConsentTextVersion: "synthetic-v1",
			ConsentPlatform:    "web",
			ConsentSurface:     "settings",
		})
	})
	tokenHash := sha256.Sum256([]byte("synthetic-confirm-token"))
	if !model.MarkProductUpdatesEmailConfirmSent(ctx, consentId, tokenHash[:], now) {
		t.Fatal("the confirmation email was not marked sent")
	}
}

// GET /preferences with the credential, and its raw body.
func preferencesEmbedTestRead(t testing.TB, self *routeAccessDbFixture, authorization string) (*model.AccountPreferencesGetResult, []byte) {
	t.Helper()
	w := self.serve(http.MethodGet, "/preferences", authorization, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /preferences: status = %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.Bytes()
	var preferences model.AccountPreferencesGetResult
	if err := json.Unmarshal(body, &preferences); err != nil {
		t.Fatalf("GET /preferences: %s: %s", err, body)
	}
	return &preferences, body
}

func preferencesEmbedTestRequireAddress(t testing.TB, self *routeAccessDbFixture, what string, authorization string) {
	t.Helper()
	preferences, _ := preferencesEmbedTestRead(t, self, authorization)
	state := preferences.ProductUpdatesEmail
	if !preferences.ProductUpdates || state == nil || state.EmailLogin || state.Email != preferencesEmbedTestEmail || state.Confirmed || state.ConfirmSentAt == "" {
		t.Fatalf("%s reads %+v %+v, want the address waiting for its confirmation", what, preferences, state)
	}
}

// An Embed network's client token reads the product-updates tick and no
// address: no email, no confirmation state, and the address nowhere in the
// body. The root token and an API key still read the address, as does an
// ordinary network's client token. Before, every credential of the network
// read the admin's address.
func TestPreferencesOmitsTheEmailForAnEmbedNetworksClientToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer model.Testing_ClearNetworkEmbedCache()
		defer model.Testing_ClearNetworkClientLimitCache()
		self := newRouteAccessDbFixture(t, ctx)
		preferencesEmbedTestAddress(t, self)
		_, clientToken := self.mintClient(t, self.key(), nil)
		client := "Bearer " + clientToken

		// an ordinary network: every credential reads the address
		preferencesEmbedTestRequireAddress(t, self, "the root token of an ordinary network", self.root())
		preferencesEmbedTestRequireAddress(t, self, "an API key of an ordinary network", self.key())
		preferencesEmbedTestRequireAddress(t, self, "a client token of an ordinary network", client)

		self.enableEmbed(t)
		preferences, body := preferencesEmbedTestRead(t, self, client)
		state := preferences.ProductUpdatesEmail
		if !preferences.ProductUpdates || state == nil || state.EmailLogin || state.Email != "" || state.Confirmed || state.ConfirmSentAt != "" {
			t.Fatalf("an Embed network's client token reads %+v %+v, want the tick and no address", preferences, state)
		}
		if strings.Contains(string(body), preferencesEmbedTestEmail) || strings.Contains(string(body), `"email":`) {
			t.Fatalf("an Embed network's client token reads the address: %s", body)
		}
		preferencesEmbedTestRequireAddress(t, self, "the root token of an Embed network", self.root())
		preferencesEmbedTestRequireAddress(t, self, "an API key of an Embed network", self.key())

		// a disable keeps the tokens it handed out from the address
		self.disableEmbed(t)
		model.Testing_ClearNetworkEmbedCache()
		model.Testing_ClearNetworkClientLimitCache()
		_, body = preferencesEmbedTestRead(t, self, client)
		if strings.Contains(string(body), preferencesEmbedTestEmail) {
			t.Fatalf("a disabled Embed network's client token reads the address: %s", body)
		}
	})
}
