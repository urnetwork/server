//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

func TestE2eUserPay2MockStoreReversals(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay2-mock-store-reversals")
		note := closing.tierNote(ctx, t, buyer)
		client := world.client(buyer.Owner())
		month := world.clock.Now().UTC().Format("2006-01")
		const amount = userPayStoreTierCredits * computeLedgerCredit
		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		settings := computetest.DefaultFakeStoresSettings()
		apple, play := world.markets.AppStore, world.markets.Play
		defer handlers.Testing_InstallAppleComputeVerifier(apple.RootCertificate(), settings.AppStore.BundleId,
			settings.AppStore.AppAppleId, settings.AppStore.Environment, productId)()
		defer controller.Testing_UseComputePlayFixture(t, play.Url(), play.TokenInfoUrl(), settings.Play.PackageName, play.AccessToken())()
		defer server.Vault.PushSimpleResource("google.yml", fmt.Appendf(nil,
			"webhook:\n  publisher_email: %q\n  audience: %q\n", settings.Play.PublisherEmail, settings.Play.Audience))()
		apple.Notifications().SetEndpoint(world.apiOrigin()+"/apple/notification", world.apiClient())
		play.Notifications().SetEndpoint(world.apiOrigin()+"/pay/play", world.apiClient())

		type market struct {
			kind                         sidecar.ComputeMarket
			notices                      *computetest.FakeStoreNotifications
			purchaseNotice, refundNotice string
			buy                          func() (string, error)
			refund                       func(string) error
			targetReference              string
			targetLot                    sidecar.Id
		}
		markets := []market{
			{
				kind: sidecar.ComputeMarketAppStore, notices: apple.Notifications(),
				purchaseNotice: "SUBSCRIBED/INITIAL_BUY", refundNotice: "REFUND", refund: apple.Refund,
				buy: func() (string, error) {
					purchase, err := apple.Subscribe(&computetest.FakeApplePurchase{
						ProductId: productId, SubscriptionGroupId: "urnetwork_pro", Payer: "dana-app-store",
						AppAccountToken: buyer.NetworkId.String(), Price: 14_990,
					})
					if err != nil {
						return "", err
					}
					return purchase.TransactionId, nil
				},
			},
			{
				kind: sidecar.ComputeMarketGooglePlay, notices: play.Notifications(),
				purchaseNotice: fmt.Sprintf("subscriptionNotification.%d", computetest.FakePlaySubscriptionPurchased),
				refundNotice:   fmt.Sprintf("voidedPurchaseNotification.%d", computetest.FakePlayVoidedSubscriptionType), refund: play.Void,
				buy: func() (string, error) {
					return play.Subscribe(&computetest.FakePlayPurchase{
						ProductId: productId, BasePlanId: "monthly", ObfuscatedAccountId: buyer.NetworkId.String(),
					})
				},
			},
		}
		deliver := func(store *market, notice *computetest.FakeStoreNotification) {
			t.Helper()
			if status, err := store.notices.Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
				t.Fatalf("deliver %s %s: HTTP %d, %v", store.kind, notice.Type, status, err)
			}
		}
		readLots := func() map[sidecar.Id]sidecar.ComputeLotRow {
			t.Helper()
			statement, err := client.Statement(ctx, month)
			if err != nil || statement == nil {
				t.Fatalf("read the buyer's statement: %+v, %v", statement, err)
			}
			lots := make(map[sidecar.Id]sidecar.ComputeLotRow, len(statement.Lots))
			for _, lot := range statement.Lots {
				if lot == nil || lot.LotId == (sidecar.Id{}) {
					t.Fatalf("invalid statement lot: %+v", lot)
				}
				lots[lot.LotId] = *lot
			}
			if len(lots) != len(statement.Lots) {
				t.Fatalf("the statement contains duplicate lot IDs: %+v", statement.Lots)
			}
			return lots
		}
		lots := readLots()
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		if len(lots) != 0 {
			t.Fatalf("the new buyer already has lots: %+v", lots)
		}
		buyPack := func(store *market) (string, sidecar.Id) {
			t.Helper()
			reference, err := store.buy()
			if err != nil || reference == "" {
				t.Fatalf("buy the %s pack: %v", store.kind, err)
			}
			notice := store.notices.Last(store.purchaseNotice)
			if notice == nil {
				t.Fatalf("%s did not emit %s", store.kind, store.purchaseNotice)
			}
			deliver(store, notice)
			credited := readLots()
			if len(credited) != len(lots)+1 {
				t.Fatalf("%s purchase has %d statement lots, want %d", store.kind, len(credited), len(lots)+1)
			}
			for id, lot := range lots {
				if !reflect.DeepEqual(lot, credited[id]) {
					t.Fatalf("%s purchase changed lot %s from %+v to %+v", store.kind, id, lot, credited[id])
				}
			}
			var lotId sidecar.Id
			for id, lot := range credited {
				if _, alreadyBought := lots[id]; alreadyBought {
					continue
				}
				if lot.Market != store.kind || lot.Kind != sidecar.ComputeLotKindSubscription || lot.AmountNanoUsd != amount ||
					lot.RemainingNanoUsd != amount || lot.ReversedTime != nil {
					t.Fatalf("%s purchase credited the wrong lot: %+v", store.kind, lot)
				}
				lotId = id
			}
			lots = credited
			return reference, lotId
		}
		for i := range markets {
			store := &markets[i]
			store.targetReference, store.targetLot = buyPack(store)
			otherReference, _ := buyPack(store)
			if store.kind != sidecar.ComputeMarketGooglePlay {
				continue
			}
			// a tier is a subscription: Play refunds one that is never acknowledged, and none is ever consumed
			for _, purchaseToken := range []string{store.targetReference, otherReference} {
				subscription, err := server.HttpGetRequireStatusOk(ctx,
					fmt.Sprintf("%s/androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/%s",
						play.Url(), url.PathEscape(settings.Play.PackageName), url.PathEscape(purchaseToken)),
					func(header http.Header) { header.Set("Authorization", "Bearer "+play.AccessToken()) },
					server.ResponseJsonObject[struct {
						AcknowledgementState string `json:"acknowledgementState"`
					}])
				if err != nil || subscription.AcknowledgementState != "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED" {
					t.Fatalf("a credited Play purchase isn't acknowledged: %q, %v", subscription.AcknowledgementState, err)
				}
			}
		}
		if acknowledged, consumed, notBuilt := play.AcknowledgeCount(), play.ConsumeCount(), play.NotBuiltRequests(); acknowledged != 2 || consumed != 0 || len(notBuilt) != 0 {
			t.Fatalf("Play took %d acknowledgements and %d consumes of two plans, and the unsupported requests %v", acknowledged, consumed, notBuilt)
		}

		readBalance := func(want int64) *sidecar.ComputeBalance {
			t.Helper()
			balance, err := client.Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want ||
				balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 || balance.State != sidecar.ComputeAccountStateActive {
				t.Fatalf("the buyer's balance should have %d nanodollars available: %+v, %v", want, balance, err)
			}
			return balance
		}
		want := int64(4 * amount)
		balance := readBalance(want)
		for i := range markets {
			store := &markets[i]
			if err := store.refund(store.targetReference); err != nil {
				t.Fatalf("refund the %s purchase: %v", store.kind, err)
			}
			notice := store.notices.Last(store.refundNotice)
			if notice == nil {
				t.Fatalf("%s did not emit %s", store.kind, store.refundNotice)
			}
			deliver(store, notice)
			want -= amount
			first := readBalance(want)
			if first.Version <= balance.Version {
				t.Fatalf("%s refund left the balance version at %d after version %d", store.kind, first.Version, balance.Version)
			}
			reversed := readLots()
			lot := reversed[store.targetLot]
			if lot.ReversedTime == nil || lot.RemainingNanoUsd != 0 {
				t.Fatalf("%s refund did not reverse lot %s: %+v", store.kind, store.targetLot, lot)
			}
			expected := lots[store.targetLot]
			expected.ReversedTime = lot.ReversedTime
			expected.RemainingNanoUsd = 0
			lots[store.targetLot] = expected
			if !reflect.DeepEqual(lots, reversed) {
				t.Fatalf("%s refund changed the statement beyond its lot: got %+v, want %+v", store.kind, reversed, lots)
			}

			deliver(store, notice)
			if replay := readBalance(want); !reflect.DeepEqual(first, replay) {
				t.Fatalf("%s refund replay changed the balance from %+v to %+v", store.kind, first, replay)
			}
			if replay := readLots(); !reflect.DeepEqual(reversed, replay) {
				t.Fatalf("%s refund replay changed the statement lots from %+v to %+v", store.kind, reversed, replay)
			}
			balance = first
		}
		// of each store's two plans the refunded one is reversed, and its credit with it
		wallet := paySoloWallet(buyer, note, 2*amount, 0, nil)
		wallet.says = []string{"state      " + string(sidecar.ComputeAccountStateActive)}
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}
