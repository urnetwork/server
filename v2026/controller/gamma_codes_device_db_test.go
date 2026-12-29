package controller

// Codes and gifts bought from a network's Gamma deposit leave the account, so a
// device's client token buys none. What is bought for the account itself takes
// it.

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// gammaTestDevice is the network's session with a device's client token.
func gammaTestDevice(owner *session.ClientSession) *session.ClientSession {
	device := *owner
	byJwt := *owner.ByJwt
	clientId := server.NewId()
	byJwt.ClientId = &clientId
	device.ByJwt = &byJwt
	return &device
}

func gammaTestSettle(f *gammaDbFixture) {
	for range 3 {
		f.run()
		f.sim.mine()
		f.now = f.now.Add(time.Minute)
	}
	f.run()
}

// A funded deposit is not charged for a code or a gift a device asks for, and is
// for the same purchases of the account's sign-in. An API key buys as before.
func TestGammaCodesTakeNoDevicesToken(t *testing.T) {
	installSyntheticPro(t)
	giftPurchaseTestConfig(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		_, _, owner := gammaDbTestNetwork(t, f.ctx, "gammacodes")
		connect.AssertEqual(t, f.run().Readiness, gammaReady)
		// the account's deposit, open and funded
		opened := gammaDbIntent(t, owner, &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib})
		connect.AssertEqual(t, opened.Error == nil, true)
		hotkey := gammaTestAccount(t, opened.DepositHotkey)
		f.sim.setDeposit(hotkey, &gammaSimDeposit{coldkey: gammaTestAccount(t, gammaTestColdkey), balance: 500_000_000_000})
		gammaTestSettle(f)
		paidBalance := f.sim.deposit(hotkey).balance

		codeArgs := func() *CreateGammaPaymentIntentArgs {
			return &CreateGammaPaymentIntentArgs{ItemId: StripeItemData1Tib, Delivery: model.CryptoDeliveryCode}
		}
		device := gammaTestDevice(owner)
		if result := gammaDbIntent(t, device, codeArgs()); result.Error == nil || result.Error.Code != "sign_in_required" || result.IntentId != "" || result.StatusToken != "" {
			t.Errorf("a device asked for a code: %+v", result.Error)
		}
		for _, delivery := range []string{model.GiftDeliveryMe, model.GiftDeliveryThem} {
			if result := giftGammaTestIntent(t, device, giftGammaTestArgs(2, delivery)); result.Error == nil || result.Error.Code != "sign_in_required" || result.OrderId != "" || result.OrderToken != "" || result.IntentId != "" {
				t.Errorf("a device asked for gifts, delivery %s: %+v", delivery, result.Error)
			}
		}
		gammaTestSettle(f)
		if balance := f.sim.deposit(hotkey).balance; balance != paidBalance {
			t.Errorf("the deposit paid %d for refused purchases", paidBalance-balance)
		}

		key := *owner
		key.ApiKeyAuthenticated = true
		for name, caller := range map[string]*session.ClientSession{"the sign-in": owner, "an api key": &key} {
			code := gammaDbIntent(t, caller, codeArgs())
			if code.Error != nil {
				t.Errorf("%s asked for a code: %+v", name, code.Error)
				continue
			}
			gammaTestSettle(f)
			if status := gammaDbStatus(t, caller, code); status.Status != gammaStatusPaid || status.BalanceCode == "" {
				t.Errorf("the code of %s: %s", name, status.Status)
			}
		}
		gift := giftGammaTestIntent(t, owner, giftGammaTestArgs(2, model.GiftDeliveryThem))
		connect.AssertEqual(t, gift.Error == nil, true)
		gammaTestSettle(f)
		connect.AssertEqual(t, giftGammaTestOrderStatus(t, owner, gift).Status, model.GiftOrderStatusPaid)
	})
}

// A plan and data a device buys for the account itself are charged and credited.
func TestGammaPurchasesForTheAccountTakeADevicesToken(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newGammaDbFixture(t)
		connect.AssertEqual(t, f.run().Readiness, gammaReady)
		for name, args := range map[string]*CreateGammaPaymentIntentArgs{
			"plan": {Plan: model.SolanaPlanMonthly},
			"data": {ItemId: StripeItemData1Tib, Delivery: model.CryptoDeliveryAccount},
		} {
			_, _, owner := gammaDbTestNetwork(t, f.ctx, "gammadevice"+name)
			device := gammaTestDevice(owner)
			intent := gammaDbIntent(t, device, args)
			if intent.Error != nil {
				t.Errorf("a device's %s is refused: %+v", name, intent.Error)
				continue
			}
			f.sim.setDeposit(gammaTestAccount(t, intent.DepositHotkey), &gammaSimDeposit{coldkey: gammaTestAccount(t, gammaTestColdkey), balance: 100_000_000_000})
			gammaTestSettle(f)
			if status := gammaDbStatus(t, device, intent); status.Status != gammaStatusPaid {
				t.Errorf("a device's %s is %s", name, status.Status)
			}
		}
	})
}
