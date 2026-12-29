package controller

// What each payment path logs of a payment company's refusal (owner 2026-12-26): its kind and its ids, and nothing of the
// payer.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	stripemeterevent "github.com/stripe/stripe-go/v85/billing/meterevent"
	stripeportal "github.com/stripe/stripe-go/v85/billingportal/session"
	stripecheckout "github.com/stripe/stripe-go/v85/checkout/session"
	"github.com/stripe/stripe-go/v85/coupon"
	"github.com/stripe/stripe-go/v85/customer"
	"github.com/stripe/stripe-go/v85/ephemeralkey"
	"github.com/stripe/stripe-go/v85/paymentintent"
	"github.com/stripe/stripe-go/v85/price"
	"github.com/stripe/stripe-go/v85/promotioncode"
	"github.com/stripe/stripe-go/v85/subscription"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Of the synthetic payer in every refusal below: a name, an email, a street and a card's last digits.
var testPaymentPayerMarks = []string{"arker", "customer.example", "4343"}

// Stripe's refusal of the synthetic payer's card, and what may be said of it.
const testPaymentStripeRefusal = `{"error":{"type":"card_error","code":"card_declined","decline_code":"generic_decline",
	"message":"the card of Marker Payer was declined","charge":"ch_refused",
	"payment_intent":{"id":"pi_refused","object":"payment_intent","receipt_email":"marker@customer.example"},
	"payment_method":{"id":"pm_refused","object":"payment_method","type":"card","card":{"last4":"4343"},
		"billing_details":{"name":"Marker Payer","email":"marker@customer.example","address":{"line1":"1 Marker Street"}}}}}`

var testPaymentStripeKept = []string{"402", "card_error card_declined generic_decline", "req_refused", "ch_refused", "pi_refused"}

// One path that asks a payment company. Its error is what its callers log and store.
type testPaymentPath struct {
	name string
	ask  func(ctx context.Context) error
}

// A company that answers status and body to every request.
func newTestPaymentCompany(t testing.TB, status int, body string) string {
	t.Helper()
	company := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Request-Id", "req_refused")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(company.Close)
	return company.URL
}

// Asks each path, and holds its error and everything logged meanwhile to the kind and ids of kept.
func requireTestPaymentPathsSayTheKind(t testing.TB, paths []*testPaymentPath, kept []string) {
	t.Helper()
	for _, path := range paths {
		var err error
		said := captureControllerStderr(t, func() { err = path.ask(context.Background()) })
		if err != nil {
			said += fmt.Sprintf("%s\n%v\n%+v", err, err, err)
		}
		for _, word := range kept {
			if !strings.Contains(said, word) {
				t.Errorf("%s: %q is not said: %q", path.name, word, said)
			}
		}
		for _, mark := range testPaymentPayerMarks {
			if strings.Contains(said, mark) {
				t.Errorf("%s: %q of the payer is said: %s", path.name, mark, said)
			}
		}
	}
}

// Sends this process's Stripe calls to url, through whatever stands before Stripe in production.
func setTestPaymentStripe(t testing.TB, url string) {
	t.Helper()
	installed := stripe.GetBackend(stripe.APIBackend)
	backend := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{URL: stripe.String(url), MaxNetworkRetries: stripe.Int64(0)})
	if _, ok := installed.(*paymentStripeBackend); ok {
		backend = newPaymentStripeBackend(backend)
	}
	previousUrl, previousToken, previousTokenFunc, previousKey := stripeApiBaseUrl, stripeApiToken, stripeApiTokenFunc, stripe.Key
	stripe.SetBackend(stripe.APIBackend, backend)
	stripeApiBaseUrl = url
	stripeApiToken = func() string { return "sk_test_synthetic_refusals" }
	stripeApiTokenFunc = stripeApiToken
	stripe.Key = stripeApiToken()
	t.Cleanup(func() {
		stripe.SetBackend(stripe.APIBackend, installed)
		stripeApiBaseUrl, stripeApiToken, stripeApiTokenFunc, stripe.Key = previousUrl, previousToken, previousTokenFunc, previousKey
	})
}

// The paths that ask Stripe through stripe-go: those of the trial's card, the checkout, the Team and the meter, and the
// call of each path that needs a database first.
func testPaymentStripeGoPaths() []*testPaymentPath {
	trial := func() *stripe.Subscription {
		return &stripe.Subscription{
			ID: "sub_synthetic", Status: stripe.SubscriptionStatusTrialing, Customer: &stripe.Customer{ID: "cus_synthetic"},
			DefaultPaymentMethod: &stripe.PaymentMethod{ID: "pm_synthetic"},
		}
	}
	meter := &stripeMeterApiClient{settings: DefaultStripeMeterSettings()}
	release := defaultStripeTrialCardAuthorizationSettings()
	release.RetryDelay = 0
	return []*testPaymentPath{
		{name: "the refused card's stamp", ask: func(context.Context) error {
			return stripeRefuseTrialCard(trial(), &stripe.PaymentMethod{ID: "pm_synthetic"}, "cvc")
		}},
		{name: "the refused trial's end", ask: func(context.Context) error { return stripeCancelRefusedTrial(trial()) }},
		{name: "the refused card's removal", ask: func(context.Context) error {
			stripeDetachRefusedCard("sub_synthetic", "pm_synthetic")
			return nil
		}},
		{name: "the release of a card's check", ask: func(context.Context) error {
			stripeReleaseTrialCardAuthorization("sub_synthetic", "pi_synthetic", release)
			return nil
		}},
		{name: "a trial's card", ask: func(context.Context) error {
			_, err := stripeSubscriptionCard(trial(), true)
			return err
		}},
		{name: "a customer's card", ask: func(context.Context) error {
			_, err := stripeCustomerDefaultCard(trial())
			return err
		}},
		{name: "a checkout's expiry", ask: func(ctx context.Context) error { return stripeCheckoutCyclingExpire(ctx, "cs_synthetic") }},
		{name: "the abandoned sheets", ask: func(context.Context) error {
			stripeCancelPendingPaymentSheetSubscriptions("cus_synthetic", server.NewId(), "")
			return nil
		}},
		{name: "a Team's prices", ask: func(ctx context.Context) error {
			_, err := stripeTeamVerifyPrices(ctx, "sk_test_synthetic_refusals", []*stripeTeamCheckoutItem{{item: stripeTeamItemSeats, priceId: "price_synthetic"}}, &model.ProTeamConfig{}, false)
			return err
		}},
		{name: "a meter's summaries", ask: func(ctx context.Context) error {
			_, err := meter.ListMeterSummaries(ctx, "mtr_synthetic", "cus_synthetic", time.Unix(0, 0), time.Unix(86400, 0))
			return err
		}},
		{name: "a checkout", ask: func(context.Context) error {
			_, err := stripecheckout.New(&stripe.CheckoutSessionParams{})
			return err
		}},
		{name: "the billing portal", ask: func(context.Context) error {
			_, err := stripeportal.New(&stripe.BillingPortalSessionParams{})
			return err
		}},
		{name: "a sheet's customer", ask: func(context.Context) error {
			_, err := customer.New(&stripe.CustomerParams{})
			return err
		}},
		{name: "a sheet's key", ask: func(context.Context) error {
			_, err := ephemeralkey.New(&stripe.EphemeralKeyParams{StripeVersion: stripe.String("synthetic")})
			return err
		}},
		{name: "a sheet's subscription", ask: func(context.Context) error {
			_, err := subscription.New(&stripe.SubscriptionParams{})
			return err
		}},
		{name: "a card's check", ask: func(context.Context) error {
			_, err := paymentintent.New(&stripe.PaymentIntentParams{})
			return err
		}},
		{name: "an offer's coupon", ask: func(context.Context) error {
			_, err := coupon.Get("synthetic", nil)
			return err
		}},
		{name: "an offer's code", ask: func(context.Context) error {
			_, err := promotioncode.New(&stripe.PromotionCodeParams{})
			return err
		}},
		{name: "a tier's price", ask: func(context.Context) error {
			prices := price.List(&stripe.PriceListParams{})
			prices.Next()
			return prices.Err()
		}},
		{name: "a meter's event", ask: func(context.Context) error {
			_, err := stripemeterevent.New(&stripe.BillingMeterEventParams{})
			return err
		}},
	}
}

// Stripe declines a card, and names its payer. No path that asks through stripe-go says who it is, stripe-go's own log
// included, and each says why Stripe refused and where support finds it.
func TestPaymentPathsSayTheKindOfStripesRefusal(t *testing.T) {
	setTestPaymentStripe(t, newTestPaymentCompany(t, http.StatusPaymentRequired, testPaymentStripeRefusal))
	requireTestPaymentPathsSayTheKind(t, testPaymentStripeGoPaths(), testPaymentStripeKept)
}

// stripe-go quotes an answer that it cannot read, whole or its first 500 bytes: a payment cut short on its way, and one
// that no error of Stripe's wraps.
func TestPaymentPathsQuoteNoAnswerOfStripesThatDoesNotRead(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
	}{
		{status: http.StatusOK, body: `{"id":"pi_refused","receipt_email":"marker@customer.example","last_payment_error":{"message":"Marker Pay`},
		{status: http.StatusPaymentRequired, body: testPaymentStripeRefusal[:200]},
		{status: http.StatusBadGateway, body: `{"payer":"Marker Payer","email":"marker@customer.example"}`},
	} {
		setTestPaymentStripe(t, newTestPaymentCompany(t, c.status, c.body))
		requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{{name: "a card's check", ask: func(context.Context) error {
			_, err := paymentintent.New(&stripe.PaymentIntentParams{})
			if err == nil {
				t.Errorf("%d: an answer that does not read is a payment", c.status)
			}
			return err
		}}}, []string{"/v1/payment_intents", errPaymentStripeUnreadable.Error()})
	}
}

// Every package function of stripe-go in this process goes through the backend whose errors hold nothing of a payer, and
// its library logs nothing. A call that never reached Stripe stays the error it was.
func TestStripeCallsGoThroughThePaymentBackend(t *testing.T) {
	for _, backendType := range []stripe.SupportedBackend{stripe.APIBackend, stripe.ConnectBackend, stripe.UploadsBackend, stripe.MeterEventsBackend} {
		backend, ok := stripe.GetBackend(backendType).(*paymentStripeBackend)
		if !ok {
			t.Fatalf("%s: the backend is %T", backendType, stripe.GetBackend(backendType))
		}
		if newPaymentStripeBackend(backend) != stripe.Backend(backend) {
			t.Errorf("%s: the backend is wrapped twice", backendType)
		}
		logger, ok := backend.Backend.(*stripe.BackendImplementation).LeveledLogger.(*stripe.LeveledLogger)
		if !ok || logger.Level != stripe.LevelNull {
			t.Errorf("%s: stripe-go logs refusals itself", backendType)
		}
	}
	setTestPaymentStripe(t, newTestPaymentCompany(t, http.StatusOK, `{}`))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	params := &stripe.PaymentIntentParams{}
	params.Context = ctx
	if _, err := paymentintent.New(params); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("a canceled call failed with: %v", err)
	}
}

// The paths that read Stripe without stripe-go.
func TestPaymentPathsSayTheKindOfStripesRefusalOverHttp(t *testing.T) {
	setTestPaymentStripe(t, newTestPaymentCompany(t, http.StatusPaymentRequired, testPaymentStripeRefusal))
	dunning := defaultStripeDunningSettings()
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{
		{name: "an event's charge", ask: func(ctx context.Context) error {
			_, err := stripeFetchCharge(ctx, "ch_synthetic")
			return err
		}},
		{name: "an event's dispute", ask: func(ctx context.Context) error {
			_, err := stripeFetchDispute(ctx, "dp_synthetic")
			return err
		}},
		{name: "a failed renewal's invoice", ask: func(ctx context.Context) error {
			_, err := stripeDunningFetchInvoice(ctx, "in_synthetic", dunning)
			return err
		}},
		{name: "a failed renewal's subscription", ask: func(ctx context.Context) error {
			_, err := stripeDunningFetchSubscription(ctx, "sub_synthetic", dunning)
			return err
		}},
		{name: "an invoice's subscription", ask: func(ctx context.Context) error {
			_, err := stripeSubscriptionForInvoice(ctx, "in_synthetic")
			return err
		}},
		{name: "the reconciler's charge", ask: func(ctx context.Context) error {
			_, err := stripeReconcileFetchCharge(ctx, "ch_synthetic")
			return err
		}},
		{name: "an x402 payment's record", ask: func(ctx context.Context) error {
			_, err := x402CreateStripeCryptoPaymentIntent(ctx, 100, "base", "0xsynthetic", "data_1tib")
			return err
		}},
	}, testPaymentStripeKept)
}

// The App Store's, Google Play's and a Solana provider's refusals, whose messages can quote the purchase asked about.
func TestPaymentPathsSayTheKindOfAStoresRefusal(t *testing.T) {
	previousAppleAuth, previousPlayAuth, previousPlayUrl, previousSolanaUrl :=
		appleServerApiAuthHeaderFunc, playAuthorizationFunc, playPublisherApiBaseUrl, solanaRpcUrlFunc
	defer func() {
		appleServerApiAuthHeaderFunc, playAuthorizationFunc, playPublisherApiBaseUrl, solanaRpcUrlFunc =
			previousAppleAuth, previousPlayAuth, previousPlayUrl, previousSolanaUrl
	}()
	appleServerApiAuthHeaderFunc = func(context.Context, http.Header) {}
	playAuthorizationFunc = func(context.Context) (string, error) { return "Bearer synthetic", nil }

	appleUrl := newTestPaymentCompany(t, http.StatusBadRequest, `{"errorCode":4000006,"errorMessage":"Marker Payer has no such transaction."}`)
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{{name: "an App Store subscription", ask: func(ctx context.Context) error {
		_, err := appleGetSubscriptionStatuses(ctx, appleUrl, "2000000000000001")
		return err
	}}}, []string{"400", "4000006"})

	playPublisherApiBaseUrl = newTestPaymentCompany(t, http.StatusForbidden,
		`{"error":{"code":403,"message":"marker@customer.example may not","errors":[{"message":"Marker Payer","reason":"permissionDenied"}],"status":"PERMISSION_DENIED"}}`)
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{{name: "a Play subscription", ask: func(ctx context.Context) error {
		_, err := playGetSubscription(ctx, "network.example", "synthetic-token")
		return err
	}}}, []string{"403", "PERMISSION_DENIED", "permissionDenied"})

	// a node answers an rpc error with a 200, or with an error status
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		url := newTestPaymentCompany(t, status, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Invalid param: Marker Payer"}}`)
		solanaRpcUrlFunc = func() string { return url }
		wallet := newCryptoRpcClient(url, "", "", cryptoRpcAuthNone, "2.0", DefaultCryptoRpcSettings())
		requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{
			{name: "a Solana payment's blockhash", ask: func(ctx context.Context) error {
				_, err := solanaRpcLatestBlockhash(ctx)
				return err
			}},
			{name: "a coin payment's transaction", ask: func(ctx context.Context) error {
				return wallet.call(ctx, "getTransaction", []any{"synthetic"}, nil)
			}},
		}, []string{"-32602"})
	}
}

// The facilitator refuses with no verdict on the payment, and names the wallet's owner.
func TestX402PathsSayTheKindOfTheFacilitatorsRefusal(t *testing.T) {
	url := newTestPaymentCompany(t, http.StatusUnauthorized,
		`{"errorType":"unauthorized","errorMessage":"Marker Payer","correlationId":"9d1f-refused","payer":"marker@customer.example"}`)
	x402ErrorTextConfig(t, url)
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{
		{name: "a payment's check", ask: func(ctx context.Context) error {
			return x402FacilitatorPost(ctx, "/verify", map[string]any{}, &X402VerifyResponse{})
		}},
		{name: "a payment's settlement", ask: func(ctx context.Context) error {
			return x402FacilitatorPost(ctx, "/settle", map[string]any{}, &X402SettleResponse{})
		}},
		{name: "the fee payers", ask: func(context.Context) error {
			_, err := x402FetchSupported(X402())
			return err
		}},
	}, []string{"401", "unauthorized", "9d1f-refused"})
}

// Coinbase's refusals: of a deposit address, of a read of the pay-ins, and of an order, which it answers with a 200.
func TestCoinbasePathsSayTheKindOfARefusal(t *testing.T) {
	_, settings := cryptoTestCoinbase(t)
	previousPayin := payinCoinbaseBaseUrl
	defer func() { payinCoinbaseBaseUrl = previousPayin }()
	url := newTestPaymentCompany(t, http.StatusForbidden, `{"errors":[{"id":"invalid_scope","message":"Marker Payer, marker@customer.example"}]}`)
	cryptoCoinbaseBaseUrl = func(string) string { return url }
	payinCoinbaseBaseUrl = func(string) string { return url }
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{
		{name: "a deposit address", ask: func(ctx context.Context) error {
			var account json.RawMessage
			return newCryptoCoinbaseReceiver(settings).do(ctx, http.MethodGet, "/v2/accounts/BTC", nil, &account)
		}},
		{name: "a pay-in", ask: func(ctx context.Context) error {
			_, err := newPayinCoinbaseClient(settings).SendStatus(ctx, "synthetic")
			return err
		}},
	}, []string{"403", "invalid_scope", "req_refused"})

	url = newTestPaymentCompany(t, http.StatusOK, `{"success":false,"error_response":{"error":"INSUFFICIENT_FUND","message":"Marker Payer","preview_failure_reason":"PREVIEW_INSUFFICIENT_FUND"}}`)
	requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{{name: "an order", ask: func(ctx context.Context) error {
		_, err := newPayinCoinbaseClient(settings).CreateLimitIoc(ctx, "synthetic", "ZEC-USDC", "1.5", "9.97")
		return err
	}}}, []string{"INSUFFICIENT_FUND PREVIEW_INSUFFICIENT_FUND"})
}

// Circle refuses the user that a wallet's setup makes, and quotes the person.
func TestCirclePathSaysTheKindOfARefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		closed := 0
		client := &circleUserClient{core: CoreCircleApiClient{
			readToken: func() string { return circleUserTestApiToken },
			readHooks: paymentReadHooks{do: func(*http.Request) (*http.Response, error) {
				response := paymentReadTestResponse(http.StatusBadRequest, `{"code":155104,"message":"Marker Payer, marker@customer.example"}`, &closed)
				response.Header = http.Header{"X-Request-Id": []string{"req_refused"}}
				return response, nil
			}},
		}}
		clientSession := newCircleUserTestCircle(t).session()
		clientSession.Ctx = context.WithValue(clientSession.Ctx, circleUserClientKey{}, client)
		requireTestPaymentPathsSayTheKind(t, []*testPaymentPath{{name: "a wallet's user", ask: func(context.Context) error {
			_, err := createCircleUser(clientSession)
			return err
		}}}, []string{"400", "155104", "req_refused"})
	})
}
