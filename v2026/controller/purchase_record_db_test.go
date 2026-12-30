package controller

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// What a balance code keeps of its purchase (purchase_record), as the row holds
// it after each provider's event. These need the test database
// (server.DefaultTestEnv).

// The purchase record in the code of the purchase event, and the code.
func purchaseRecordTestRow(t testing.TB, ctx context.Context, purchaseEventId string) (map[string]any, *model.BalanceCode) {
	balanceCodeId, err := model.GetBalanceCodeIdForPurchaseEventId(ctx, purchaseEventId)
	connect.AssertEqual(t, err, nil)
	balanceCode, err := model.GetBalanceCode(ctx, balanceCodeId)
	connect.AssertEqual(t, err, nil)
	record := map[string]any{}
	connect.AssertEqual(t, json.Unmarshal([]byte(balanceCode.PurchaseRecord), &record), nil)
	return record, balanceCode
}

// TestStripePurchaseRecordKeepsOnlyThePurchase: each line of a checkout keeps
// its amount, currency, product and quantity. The code names its session and
// the address it is sent to in their own columns.
func TestStripePurchaseRecordKeepsOnlyThePurchase(t *testing.T) {
	installSyntheticPro(t)
	stripeBuyDataTestEnv(t, nil)
	payDataMessageTestEnv(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "purchaserecordstripe", server.NewId())

		subscriptionId := "sub_test_record"
		line := func(lineItemId string, amountTotal int, quantity int) *StripeLineItem {
			return &StripeLineItem{
				Id:           lineItemId,
				AmountTotal:  amountTotal,
				Amount:       int64(amountTotal),
				Currency:     "usd",
				Description:  "1 TiB of data",
				Price:        &StripeLineItemProduct{Id: "price_1tib", Product: "prod_1tib", UnitAmount: 500},
				Quantity:     quantity,
				Type:         "line_item",
				Subscription: &subscriptionId,
				Period:       &StripeLineItemPeriod{Start: 1, End: 2},
			}
		}
		connect.AssertEqual(t, stripeFulfillCheckoutLineItems(
			ctx,
			"cs_test_record_1",
			[]*StripeLineItem{line("li_1", 1000, 2), line("li_2", 500, 1)},
			"buyer@bringyour.com",
			&networkId,
			"",
		), nil)

		for lineIndex, want := range []map[string]any{
			{"amount_total": 1000.0, "currency": "usd", "product": "prod_1tib", "quantity": 2.0},
			{"amount_total": 500.0, "currency": "usd", "product": "prod_1tib", "quantity": 1.0},
		} {
			purchaseEventId := stripeCheckoutPurchaseEventId("cs_test_record_1", lineIndex)
			record, balanceCode := purchaseRecordTestRow(t, ctx, purchaseEventId)
			connect.AssertEqual(t, record, want)
			connect.AssertEqual(t, balanceCode.PurchaseEventId, purchaseEventId)
			connect.AssertEqual(t, balanceCode.PurchaseEmail, "buyer@bringyour.com")
		}
	})
}

// A confirmed charge of a 1TiB data pack that brought 3 USD, with this metadata.
func coinbasePurchaseRecordTestEvent(chargeId string, metadata *CoinbaseEventDataMetadata) *CoinbaseWebhookArgs {
	return &CoinbaseWebhookArgs{
		Event: &CoinbaseEvent{
			Id:   "evt_" + chargeId,
			Type: "charge:confirmed",
			Data: &CoinbaseEventData{
				Id:          chargeId,
				Name:        "1TiB",
				Description: "1 TiB of data",
				Payments: []*CoinbaseEventDataPayment{
					{Net: &CoinbaseEventDataPaymentNet{
						Local:  &CoinbaseEventDataPaymentAmount{Amount: "3.00", Currency: "USD"},
						Crypto: &CoinbaseEventDataPaymentAmount{Amount: "0.001", Currency: "ETH"},
					}},
				},
				Checkout: &CoinbaseEventDataCheckout{Id: "checkout_" + chargeId},
				Metadata: metadata,
			},
		},
	}
}

// TestCoinbasePurchaseRecordKeepsOnlyThePurchase: a charge keeps its name,
// amount and currency, and the id of the network it names. The code holds the
// charge's id, the address it is sent to and the network it landed on in their
// own columns, and a repeated event finds it by the charge's id.
func TestCoinbasePurchaseRecordKeepsOnlyThePurchase(t *testing.T) {
	installSyntheticPro(t)
	coinbaseBuyDataTestEnv(t)
	payDataMessageTestEnv(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "purchaserecordcoinbase", server.NewId())

		event := coinbasePurchaseRecordTestEvent("charge_record_1", &CoinbaseEventDataMetadata{
			Email:          "buyer@bringyour.com",
			ApplyToNetwork: payDataMetadataApplyYes,
			NetworkId:      networkId.String(),
			NetworkName:    "purchaserecordcoinbase",
		})
		for range 2 {
			_, err := CoinbaseWebhook(event, reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err, nil)

			record, balanceCode := purchaseRecordTestRow(t, ctx, "charge_record_1")
			connect.AssertEqual(t, record, map[string]any{
				"name": "1TiB", "amount": "3.00", "currency": "USD", "network_id": networkId.String(),
			})
			connect.AssertEqual(t, balanceCode.PurchaseEventId, "charge_record_1")
			connect.AssertEqual(t, balanceCode.PurchaseEmail, "buyer@bringyour.com")
			connect.AssertEqual(t, balanceCode.RedeemNetworkId, &networkId)
			connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 1)
		}

		// a charge that names no network
		_, err := CoinbaseWebhook(coinbasePurchaseRecordTestEvent("charge_record_2", &CoinbaseEventDataMetadata{
			Email: "buyer@bringyour.com",
		}), reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)
		record, balanceCode := purchaseRecordTestRow(t, ctx, "charge_record_2")
		connect.AssertEqual(t, record, map[string]any{"name": "1TiB", "amount": "3.00", "currency": "USD"})
		connect.AssertEqual(t, balanceCode.RedeemNetworkId, nil)
	})
}

// TestCoinbasePurchaseRecordNamesTheNetworkOfAnUndeliveredPurchase: when the
// data does not land on the network the charge names, the code is not redeemed
// and has no network of its own, and its record says which network it was for.
func TestCoinbasePurchaseRecordNamesTheNetworkOfAnUndeliveredPurchase(t *testing.T) {
	installSyntheticPro(t)
	coinbaseBuyDataTestEnv(t)
	messages := payDataMessageTestEnv(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// no network has this id, so nothing can land there
		networkId := server.NewId()

		_, err := CoinbaseWebhook(coinbasePurchaseRecordTestEvent("charge_undelivered_1", &CoinbaseEventDataMetadata{
			Email:          "buyer@bringyour.com",
			ApplyToNetwork: payDataMetadataApplyYes,
			NetworkId:      networkId.String(),
			NetworkName:    "purchaserecordgone",
		}), reconcileTestSession(t, ctx))
		connect.AssertEqual(t, err, nil)

		record, balanceCode := purchaseRecordTestRow(t, ctx, "charge_undelivered_1")
		connect.AssertEqual(t, balanceCode.RedeemTime.IsZero(), true)
		connect.AssertEqual(t, balanceCode.RedeemNetworkId, nil)
		connect.AssertEqual(t, record, map[string]any{
			"name": "1TiB", "amount": "3.00", "currency": "USD", "network_id": networkId.String(),
		})

		// the buyer has the code by email
		select {
		case template := <-messages:
			_, ok := template.(*SubscriptionTransferBalanceCodeTemplate)
			connect.AssertEqual(t, ok, true)
		default:
			t.Fatal("expected the code's email")
		}
	})
}

// TestCoinbasePurchaseWithoutAmountMakesNoCode: a charge whose payment names no
// amount, or one that is no number, is an error and leaves no code, so a
// repeated event can still deliver it.
func TestCoinbasePurchaseWithoutAmountMakesNoCode(t *testing.T) {
	installSyntheticPro(t)
	coinbaseBuyDataTestEnv(t)
	payDataMessageTestEnv(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		for chargeId, payments := range map[string][]*CoinbaseEventDataPayment{
			"charge_no_payments": nil,
			"charge_no_local":    {{Net: &CoinbaseEventDataPaymentNet{}}},
			"charge_no_number": {{Net: &CoinbaseEventDataPaymentNet{
				Local: &CoinbaseEventDataPaymentAmount{Amount: "abc", Currency: "USD"},
			}}},
		} {
			event := coinbasePurchaseRecordTestEvent(chargeId, &CoinbaseEventDataMetadata{Email: "buyer@bringyour.com"})
			event.Event.Data.Payments = payments
			_, err := CoinbaseWebhook(event, reconcileTestSession(t, ctx))
			connect.AssertEqual(t, err != nil, true)

			_, err = model.GetBalanceCodeIdForPurchaseEventId(ctx, chargeId)
			connect.AssertEqual(t, err != nil, true)
		}
	})
}
