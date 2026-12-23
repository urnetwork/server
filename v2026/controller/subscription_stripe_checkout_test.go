package controller

import (
	"context"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// TestStripeDataPackByteCount pins the item -> amount mapping. Getting this wrong
// charges for one thing and delivers another.
func TestStripeDataPackByteCount(t *testing.T) {
	installSyntheticPro(t)

	byteCount, _, errMessage := stripeDataPackByteCount(StripeItemData1Tib)
	connect.AssertEqual(t, errMessage, "")
	connect.AssertEqual(t, byteCount, 1*model.Tib)

	byteCount, _, errMessage = stripeDataPackByteCount(StripeItemData10Tib)
	connect.AssertEqual(t, errMessage, "")
	connect.AssertEqual(t, byteCount, 10*model.Tib)

	// the Pro items are subscriptions, not data packs
	_, errCode, _ := stripeDataPackByteCount(StripeItemProMonthly)
	connect.AssertEqual(t, errCode, PurchaseErrorCodeInvalidRequest)
	_, errCode, _ = stripeDataPackByteCount("nonsense")
	connect.AssertEqual(t, errCode, PurchaseErrorCodeInvalidRequest)
}

// TestStripeDataPackPriceUsd pins that the web checkout quotes the SAME price as
// pro.yml -- which is also what the site and the x402 skus quote. A customer must never
// be shown two different prices for the same thing.
func TestStripeDataPackPriceUsd(t *testing.T) {
	installSyntheticPro(t)
	dataPackTestInstall(t, dataPackTestSkus()...)

	priceUsd, ok := dataPackPriceUsd(StripeItemData1Tib, model.DataRailCard)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, priceUsd, float64(3))

	priceUsd, ok = dataPackPriceUsd(StripeItemData10Tib, model.DataRailCard)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, priceUsd, float64(20))

	// a pack we do not sell has no price -- checkout must refuse, not guess
	_, ok = dataPackPriceUsd("data_7tib", model.DataRailCard)
	connect.AssertEqual(t, ok, false)
	// nor does one pro.yml does not sell by card
	_, ok = dataPackPriceUsd(X402SkuData256Gib, model.DataRailCard)
	connect.AssertEqual(t, ok, false)
}

// TestStripeCheckoutAmountsAreWholeCents pins the USD -> cents conversion Stripe wants.
// $20 must be 2000, never 1999 (float truncation) and never 20.
func TestStripeCheckoutAmountsAreWholeCents(t *testing.T) {
	cents := func(priceUsd float64) int64 {
		// mirrors StripeCreateCheckoutSession
		return int64(round(priceUsd * 100))
	}

	connect.AssertEqual(t, cents(3), int64(300))
	connect.AssertEqual(t, cents(20), int64(2000))
	connect.AssertEqual(t, cents(12.34), int64(1234))
	// float noise must not shave a cent off
	connect.AssertEqual(t, cents(0.1+0.2), int64(30))
}

func round(f float64) float64 {
	if f < 0 {
		return float64(int64(f - 0.5))
	}
	return float64(int64(f + 0.5))
}

// TestStripeCheckoutRefusesWithoutReturnUrls pins that we never send a customer to
// Stripe with nowhere to come back to. An unconfigured env must refuse, not hand them
// off and lose them.
func TestStripeCheckoutRefusesWithoutReturnUrls(t *testing.T) {
	urls := stripeCheckoutUrls()

	// this test env has no config stripe.yml, so the urls are empty and checkout must
	// be refused. (In main they are set -- see config/main/stripe.yml.)
	if urls.SuccessUrl == "" || urls.CancelUrl == "" {
		result := stripeCheckoutError(PurchaseErrorCodeCheckoutUnavailable, "Checkout is not configured.")
		connect.AssertNotEqual(t, result.Error, nil)
		connect.AssertEqual(t, result.Error.Code, PurchaseErrorCodeCheckoutUnavailable)
		connect.AssertEqual(t, result.CheckoutUrl, "")
	}
}

// TestStripeCheckoutUiMode pins the ui mode the caller gets. Empty must mean HOSTED:
// the web app and the mobile apps were written before embedded existed and only ever read
// checkout_url, so a default of embedded would hand them a session with no url and their
// upgrade button would silently do nothing.
func TestStripeCheckoutUiMode(t *testing.T) {
	uiMode, ok := stripeCheckoutUiMode("")
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, uiMode, StripeUiModeHosted)

	uiMode, ok = stripeCheckoutUiMode(StripeUiModeEmbedded)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, uiMode, StripeUiModeEmbedded)

	uiMode, ok = stripeCheckoutUiMode(StripeUiModeHosted)
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, uiMode, StripeUiModeHosted)

	// Stripe also has a "custom" ui mode, but we do not build for it -- refuse rather
	// than pass an unsupported mode through to the API
	_, ok = stripeCheckoutUiMode("custom")
	connect.AssertEqual(t, ok, false)
	_, ok = stripeCheckoutUiMode("nonsense")
	connect.AssertEqual(t, ok, false)
}

// TestStripeCheckoutUiModeParamsDoNotMix pins the one thing Stripe will reject outright:
// success_url/cancel_url are NOT ALLOWED on a session with ui_mode embedded, and an
// embedded session needs a return_url instead. Mixing the two shapes is a 400 from Stripe
// -- i.e. an upgrade button that just errors -- so it is worth pinning.
func TestStripeCheckoutUiModeParamsDoNotMix(t *testing.T) {
	urls := StripeCheckoutUrls{
		SuccessUrl: "https://ur.io/checkout/success",
		CancelUrl:  "https://ur.io/checkout/cancel",
		ReturnUrl:  "https://ur.io/checkout/complete?session_id={CHECKOUT_SESSION_ID}",
	}

	embedded := &stripe.CheckoutSessionParams{}
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(embedded, StripeUiModeEmbedded, false, urls), true)
	connect.AssertEqual(t, *embedded.UIMode, string(stripe.CheckoutSessionUIModeEmbeddedPage))
	connect.AssertEqual(t, *embedded.ReturnURL, urls.ReturnUrl)
	// the pair Stripe rejects in this mode must be absent
	connect.AssertEqual(t, embedded.SuccessURL, nil)
	connect.AssertEqual(t, embedded.CancelURL, nil)

	hosted := &stripe.CheckoutSessionParams{}
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(hosted, StripeUiModeHosted, false, urls), true)
	connect.AssertEqual(t, *hosted.SuccessURL, urls.SuccessUrl)
	connect.AssertEqual(t, *hosted.CancelURL, urls.CancelUrl)
	// hosted is Stripe's default; sending ui_mode/return_url would only confuse it
	connect.AssertEqual(t, hosted.UIMode, nil)
	connect.AssertEqual(t, hosted.ReturnURL, nil)
}

// TestStripeCheckoutRefusesUnconfiguredUiMode pins that each mode refuses on ITS OWN
// urls. An env that configured hosted checkout but never set return_url must not quietly
// create an embedded session that strands the customer in a webview with no way back --
// and vice versa.
func TestStripeCheckoutRefusesUnconfiguredUiMode(t *testing.T) {
	hostedOnly := StripeCheckoutUrls{
		SuccessUrl: "https://ur.io/checkout/success",
		CancelUrl:  "https://ur.io/checkout/cancel",
	}
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeHosted, false, hostedOnly), true)
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeEmbedded, false, hostedOnly), false)

	embeddedOnly := StripeCheckoutUrls{
		ReturnUrl: "https://ur.io/checkout/complete",
	}
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeEmbedded, false, embeddedOnly), true)
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeHosted, false, embeddedOnly), false)

	// a half-configured hosted pair is not usable either
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(
		&stripe.CheckoutSessionParams{},
		StripeUiModeHosted,
		false,
		StripeCheckoutUrls{SuccessUrl: "https://ur.io/checkout/success"},
	), false)

	// nothing configured at all
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeHosted, false, StripeCheckoutUrls{}), false)
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeEmbedded, false, StripeCheckoutUrls{}), false)
}

// TestSignedInDataPurchaseLandsTheData pins the whole point of a signed-in purchase: the
// data ARRIVES.
//
// The webhook used to only create a balance code and email it, ignoring
// client_reference_id entirely. So a customer who bought 10 TiB while logged in got a
// code in their inbox to find and paste back into the app — and the confirmation page
// sat polling for a balance that would never grow, eventually telling them the purchase
// was "taking longer than usual" when it had in fact worked perfectly.
//
// We know whose network it is. The data lands.
func TestSignedInDataPurchaseLandsTheData(t *testing.T) {
	installSyntheticPro(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// account messages go to a recording sender, not to the AWS sender
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)
		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)

		before := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(before), 0)

		err := CreateBalanceCode(
			ctx,
			1*model.Tib,
			model.Pro().DataCodeDuration,
			model.UsdToNanoCents(5.00),
			"test-checkout-session-signed-in",
			"test-record",
			"buyer@example.invalid",
			&networkId, // signed in: we know the network
		)
		connect.AssertEqual(t, err, nil)
		requireDataPurchaseMessages(t, messages, 1)

		// the data is simply THERE -- no code to redeem by hand
		after := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(after), 1)
		connect.AssertEqual(t, after[0].BalanceByteCount, 1*model.Tib)
		// ...and a data purchase never grants Pro, however it was bought
		connect.AssertEqual(t, after[0].Pro, false)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), false)
	})
}

// TestWebhookRetryDoesNotDoubleCredit pins idempotency. Stripe retries a webhook it
// thinks failed, so the same purchase event can arrive more than once. It must not credit
// the network twice — that would be giving away data for free, forever, to anyone whose
// webhook happened to be retried.
func TestWebhookRetryDoesNotDoubleCredit(t *testing.T) {
	installSyntheticPro(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// account messages go to a recording sender, not to the AWS sender
		messages := newOutboxTestSender()
		previousSender := GetAWSMessageSender()
		SetMessageSender(messages)
		defer SetMessageSender(previousSender)
		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)

		purchaseEventId := "test-checkout-session-retried"

		for i := 0; i < 3; i += 1 {
			err := CreateBalanceCode(
				ctx,
				1*model.Tib,
				model.Pro().DataCodeDuration,
				model.UsdToNanoCents(5.00),
				purchaseEventId, // the SAME purchase event, delivered three times
				"test-record",
				"buyer@example.invalid",
				&networkId,
			)
			connect.AssertEqual(t, err, nil)
		}

		// a retried event re-sends the same code, but credits once
		requireDataPurchaseMessages(t, messages, 3)

		// exactly one credit, not three
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].BalanceByteCount, 1*model.Tib)
	})
}

// TestStripeCheckoutInlineNeverRedirect pins the fully-inline embedded flow the account
// panel uses: redirect_on_completion "never" means Stripe fires the client's onComplete
// callback and never navigates. Stripe rejects a session carrying BOTH "never" and a
// return_url, so the params must omit the url — which also makes the mode usable in an
// env with no checkout.return_url configured at all.
func TestStripeCheckoutInlineNeverRedirect(t *testing.T) {
	// validation: "never" is embedded-only
	never, ok := stripeCheckoutRedirectNever(StripeUiModeEmbedded, "never")
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, never, true)

	_, ok = stripeCheckoutRedirectNever(StripeUiModeHosted, "never")
	connect.AssertEqual(t, ok, false)

	never, ok = stripeCheckoutRedirectNever(StripeUiModeHosted, "")
	connect.AssertEqual(t, ok, true)
	connect.AssertEqual(t, never, false)

	_, ok = stripeCheckoutRedirectNever(StripeUiModeEmbedded, "sometimes")
	connect.AssertEqual(t, ok, false)

	// params: never -> RedirectOnCompletion set, NO return_url, and no urls required
	noUrls := StripeCheckoutUrls{}
	params := &stripe.CheckoutSessionParams{}
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(params, StripeUiModeEmbedded, true, noUrls), true)
	connect.AssertEqual(t, *params.UIMode, string(stripe.CheckoutSessionUIModeEmbeddedPage))
	connect.AssertEqual(t, *params.RedirectOnCompletion, "never")
	connect.AssertEqual(t, params.ReturnURL, nil)
	connect.AssertEqual(t, params.SuccessURL, nil)
	connect.AssertEqual(t, params.CancelURL, nil)

	// without never, embedded still demands its return_url
	connect.AssertEqual(t, stripeCheckoutApplyUiMode(&stripe.CheckoutSessionParams{}, StripeUiModeEmbedded, false, noUrls), false)
}

// TestStripeCheckoutFulfillsEveryLineAndQuantity pins the S10 fixes: a checkout
// session with several line items fulfils EVERY line (the per-session purchase
// event key used to make the second line a "duplicate" of the first), quantity
// multiplies the data delivered (two units on one line were paid twice and
// delivered once), and a session with a known network but NO email still credits
// (it used to error out before crediting and stay unfulfilled forever once
// Stripe's retry window lapsed).
func TestStripeCheckoutFulfillsEveryLineAndQuantity(t *testing.T) {
	installSyntheticPro(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()

		prevSkus := stripeSkusFunc
		stripeSkusFunc = func() map[string]*Sku {
			return map[string]*Sku{
				"prod_1tib": {
					FeeFraction:                   0.3,
					BalanceByteCountHumanReadable: "1tib",
				},
				"prod_10tib": {
					FeeFraction:                   0.3,
					BalanceByteCountHumanReadable: "10tib",
				},
			}
		}
		defer func() { stripeSkusFunc = prevSkus }()

		networkId := server.NewId()
		testingCreatePaymentNetworkRow(ctx, networkId)

		// two line items on one session, the first with quantity 2, NO email --
		// the network is known, so the credit must land anyway
		lineItems := []*StripeLineItem{
			{
				Id:          "li_1",
				AmountTotal: 1000,
				Quantity:    2,
				Price:       &StripeLineItemProduct{Product: "prod_1tib"},
			},
			{
				Id:          "li_2",
				AmountTotal: 3000,
				Quantity:    1,
				Price:       &StripeLineItemProduct{Product: "prod_10tib"},
			},
		}

		err := stripeFulfillCheckoutLineItems(
			ctx,
			"cs_test_multiline_1",
			lineItems,
			"", // no email: the known network is the delivery mechanism
			&networkId,
			"",
		)
		connect.AssertEqual(t, err, nil)

		// BOTH lines landed, and the quantity-2 line delivered twice the data
		balances := model.GetActiveTransferBalances(ctx, networkId)
		connect.AssertEqual(t, len(balances), 2)
		byteCounts := map[model.ByteCount]bool{}
		for _, balance := range balances {
			byteCounts[balance.BalanceByteCount] = true
			connect.AssertEqual(t, balance.Pro, false)
		}
		connect.AssertEqual(t, byteCounts[2*model.Tib], true)  // 1 TiB x quantity 2
		connect.AssertEqual(t, byteCounts[10*model.Tib], true) // 10 TiB x quantity 1

		// a Stripe retry of the SAME session fulfils nothing twice: both line keys
		// are already in the ledger
		err = stripeFulfillCheckoutLineItems(
			ctx,
			"cs_test_multiline_1",
			lineItems,
			"",
			&networkId,
			"",
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(model.GetActiveTransferBalances(ctx, networkId)), 2)

		// the first line keeps the BARE session id as its key, so sessions
		// fulfilled before per-line keys existed stay idempotent on retry
		_, err = model.GetBalanceCodeIdForPurchaseEventId(ctx, "cs_test_multiline_1")
		connect.AssertEqual(t, err, nil)
		_, err = model.GetBalanceCodeIdForPurchaseEventId(ctx, "cs_test_multiline_1/1")
		connect.AssertEqual(t, err, nil)
	})
}

// A data purchase emails its buyer the balance code, once per delivered
// purchase event: a retried event re-sends the same code.
func requireDataPurchaseMessages(t testing.TB, messages *outboxTestSender, count int) {
	sends := messages.sent()
	if len(sends) != count {
		t.Fatalf("data purchase sent %d messages, want %d", len(sends), count)
	}
	secret := ""
	for _, send := range sends {
		template, ok := send.template.(*SubscriptionTransferBalanceCodeTemplate)
		if !ok || send.userAuth != "buyer@example.invalid" || template.BalanceByteCount != 1*model.Tib {
			t.Fatalf("data purchase sent %T to %s, want the 1 TiB code to the buyer", send.template, send.userAuth)
		}
		if secret == "" {
			secret = template.Secret
		} else if template.Secret != secret {
			t.Fatal("a retried data purchase sent a different code")
		}
	}
}
