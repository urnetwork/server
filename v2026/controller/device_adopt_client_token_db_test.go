package controller_test

// An adopted device's client token on an ordinary network, where the network's
// app and the device meet one purchase: it is never handed the network's open
// crypto invoice, and it cancels no gift order the network's Gamma deposit pays
// (model.ClientCredentialRefusesAdmin, AUTHZ1.md §14). Served through the api's
// real route table (api.Routes()), as a client calls it. Needs the test
// database.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// adoptedDeviceTestToken adopts a device into the fixture's network through its
// routes, and returns the device's client token.
func adoptedDeviceTestToken(t testing.TB, ctx context.Context, f *moneyRouteFixture) string {
	t.Helper()
	if model.NetworkRefusesClientAdmin(ctx, f.networkId) {
		t.Fatal("the network is not an ordinary one")
	}
	created := moneyTestAnswer[model.DeviceCreateAdoptCodeResult](t, "create-adopt-code", f.post(ctx, "/device/create-adopt-code", "", "", map[string]any{
		"device_name": "synthetic device",
		"device_spec": "synthetic",
	}))
	added := moneyTestAnswer[model.DeviceAddResult](t, "device/add", f.post(ctx, "/device/add", f.bearer(), "", map[string]any{"code": created.AdoptCode}))
	if added.Error != nil {
		t.Fatalf("device/add = %+v", added.Error)
	}
	confirmed := moneyTestAnswer[model.DeviceConfirmAdoptResult](t, "confirm-adopt", f.post(ctx, "/device/confirm-adopt", "", "", map[string]any{
		"adopt_code":              created.AdoptCode,
		"adopt_secret":            created.AdoptSecret,
		"associated_network_name": f.networkName,
	}))
	if confirmed.Error != nil || confirmed.ByClientJwt == "" {
		t.Fatalf("confirm-adopt = %+v", confirmed.Error)
	}
	return confirmed.ByClientJwt
}

// adoptedDeviceTestAppToken is a client token of the network's own app.
func adoptedDeviceTestAppToken(ctx context.Context, f *moneyRouteFixture) string {
	deviceId, clientId := server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, f.networkId, deviceId, clientId, "synthetic app", "test")
	return session.NewByJwt(f.networkId, f.userId, f.networkName, false, false).Client(deviceId, clientId).Testing_Sign()
}

// The network's app is handed the network's open invoice of a purchase again,
// and an adopted device asking for the same purchase gets one of its own.
func TestAnAdoptedDeviceIsNeverHandedTheNetworksInvoice(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		f := newMoneyRouteFixture(t, ctx)
		controller.CryptoIntentOwnerTestUseCrypto(t, ctx)
		deviceToken := adoptedDeviceTestToken(t, ctx, f)
		appToken := adoptedDeviceTestAppToken(ctx, f)
		body := map[string]any{
			"asset":             model.CryptoAssetXmr,
			"item_id":           controller.StripeItemData1Tib,
			"shows_refund_code": true,
		}
		invoice := func(what string, token string) *cryptoOwnerTestInvoice {
			answer := moneyTestAnswer[cryptoOwnerTestInvoice](t, what, cryptoOwnerTestPostAs(ctx, f, "198.51.100.41:4000", token, "/pay/crypto/intent", body))
			if answer.Error != nil {
				t.Fatalf("%s was answered %+v", what, answer)
			}
			return answer
		}

		network := invoice("the network", f.token)
		device := invoice("the adopted device", deviceToken)
		if device.IntentId == network.IntentId || device.Address == network.Address {
			t.Errorf("the adopted device was handed the network's invoice %s", network.IntentId)
		}
		if again := invoice("the network again", f.token); again.IntentId != network.IntentId {
			t.Errorf("the network asking again got the invoice %s, want its open one %s", again.IntentId, network.IntentId)
		}
		if app := invoice("the network's app", appToken); app.IntentId != network.IntentId {
			t.Errorf("the network's app got the invoice %s, want the network's open one %s", app.IntentId, network.IntentId)
		}
	})
}

// The cancel by sign-in, and the read of the orders it cancels, refuse an
// adopted device with the client token gate's 403, and the order stays open.
func TestAnAdoptedDeviceCannotCancelTheNetworksGiftOrder(t *testing.T) {
	controller.MoneyIdempotencyTestInstallSyntheticPro(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_ClearDeviceAdoptLineageCache()
		gamma := controller.NewMoneyIdempotencyTestGamma(t)
		t.Cleanup(model.Testing_SetGiftConfig(model.Testing_GiftConfig()))
		f := newMoneyRouteFixture(t, ctx)
		gamma.Run()
		f.post(ctx, "/pay/gift/gamma-intent", f.bearer(), server.NewId().String(), giftGammaRecheckTestBody())
		orderId, _ := giftGammaRecheckTestReadOpenOrder(t, ctx, f)
		device := "Bearer " + adoptedDeviceTestToken(t, ctx, f)

		read := giftGammaRecheckTestRead(ctx, f, device)
		if read.Code != http.StatusForbidden || strings.TrimSpace(read.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Errorf("the adopted device's read of the orders was answered %d %s, not 403 refused", read.Code, read.Body.String())
		}
		cancelled := giftGammaRecheckTestCancelBySignIn(ctx, f, device, orderId)
		if cancelled.Code != http.StatusForbidden || strings.TrimSpace(cancelled.Body.String()) != router.ClientCredentialRefusedMessage {
			t.Errorf("the adopted device's cancel was answered %d %s, not 403 refused", cancelled.Code, cancelled.Body.String())
		}
		if voided := giftGammaRecheckTestVoided(t, ctx, f); voided != 0 {
			t.Errorf("the adopted device voided %d gift purchases of the network", voided)
		}
		if openOrderId, _ := giftGammaRecheckTestReadOpenOrder(t, ctx, f); openOrderId != orderId {
			t.Errorf("the network's open order is %s, want %s", openOrderId, orderId)
		}
	})
}
