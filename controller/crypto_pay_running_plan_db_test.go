package controller

// A plan paid once with a coin beside another plan (crypto_pay_running_plan.go):
// refused while the other plan renews, before an address or an amount is given
// out, and allowed beside every plan that charges nothing again. A payment that
// arrives anyway is credited, and its term starts where the paid Pro ends.
// Against the test database, with a synthetic Stripe, App Store and Google Play.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const runningPlanTestDay = 24 * time.Hour

// runningPlanStripe is a synthetic Stripe with the two reads the refusal makes:
// a customer's subscriptions, and the subscription an invoice billed.
type runningPlanStripe struct {
	stateLock sync.Mutex
	// customer id -> its subscriptions
	customers map[string][]map[string]any
	// invoice id -> its subscription, nil for an invoice that billed none; an
	// invoice it doesn't have is a server error
	invoices map[string]map[string]any
	// invoice id -> the status it answers instead
	statuses map[string]int
	// answer every read with a server error
	down bool
}

func (self *runningPlanStripe) setCustomer(customerId string, subs ...map[string]any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.customers[customerId] = subs
}

func (self *runningPlanStripe) setInvoice(invoiceId string, sub map[string]any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.invoices[invoiceId] = sub
}

func (self *runningPlanStripe) setInvoiceStatus(invoiceId string, status int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statuses[invoiceId] = status
}

func (self *runningPlanStripe) setDown() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = true
}

func installRunningPlanStripe(t testing.TB) *runningPlanStripe {
	fake := &runningPlanStripe{
		customers: map[string][]map[string]any{},
		invoices:  map[string]map[string]any{},
		statuses:  map[string]int{},
	}
	answer := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if fake.down {
			answer(w, http.StatusInternalServerError, map[string]any{})
			return
		}
		subs := fake.customers[r.URL.Query().Get("customer")]
		if subs == nil {
			subs = []map[string]any{}
		}
		answer(w, http.StatusOK, map[string]any{"object": "list", "data": subs, "has_more": false})
	})
	mux.HandleFunc("GET /v1/invoices/{id}", func(w http.ResponseWriter, r *http.Request) {
		fake.stateLock.Lock()
		defer fake.stateLock.Unlock()
		if status := fake.statuses[r.PathValue("id")]; status != 0 && !fake.down {
			answer(w, status, map[string]any{})
			return
		}
		sub, ok := fake.invoices[r.PathValue("id")]
		if ok && sub == nil && !fake.down {
			answer(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "object": "invoice", "customer": "cus_once", "subscription": nil})
			return
		}
		if fake.down || !ok {
			answer(w, http.StatusInternalServerError, map[string]any{})
			return
		}
		answer(w, http.StatusOK, map[string]any{"id": r.PathValue("id"), "object": "invoice", "customer": sub["customer"], "subscription": sub})
	})
	testServer := httptest.NewServer(mux)

	previousBaseUrl := stripeApiBaseUrl
	previousTokenFunc := stripeApiTokenFunc
	stripeApiBaseUrl = testServer.URL
	stripeApiTokenFunc = func() string { return "synthetic-running-plan" }
	t.Cleanup(func() {
		stripeApiBaseUrl = previousBaseUrl
		stripeApiTokenFunc = previousTokenFunc
		testServer.Close()
	})
	return fake
}

// A synthetic subscription of Stripe's shape, with the given fields on top.
func runningPlanSub(customerId string, status string, fields map[string]any) map[string]any {
	sub := map[string]any{
		"id":                     "sub_" + server.NewId().String(),
		"object":                 "subscription",
		"customer":               customerId,
		"status":                 status,
		"cancel_at_period_end":   false,
		"default_payment_method": "pm_synthetic",
		"metadata":               map[string]any{},
	}
	for name, value := range fields {
		sub[name] = value
	}
	return sub
}

// runningPlanStoreStates replaces the App Store and Google Play lookups by the
// states of their handles; a handle with none is a store that can't answer, and
// one with a nil state is a transaction Apple doesn't know.
func runningPlanStoreStates(t testing.TB) map[string]*subscriptionStoreState {
	states := map[string]*subscriptionStoreState{}
	lookup := func(ctx context.Context, handle string) (*subscriptionStoreState, error) {
		state, ok := states[handle]
		if !ok {
			return nil, errors.New("synthetic store failure")
		}
		if state == nil {
			return nil, fmt.Errorf("App Store sandbox: %w", &server.HttpStatusError{
				StatusCode:   http.StatusNotFound,
				ResponseBody: `{"errorCode":4040010,"errorMessage":"Transaction id not found."}`,
			})
		}
		return state, nil
	}
	previous := subscriptionStoreLookups
	subscriptionStoreLookups.apple = lookup
	subscriptionStoreLookups.google = lookup
	t.Cleanup(func() { subscriptionStoreLookups = previous })
	return states
}

// runningPlanWindow records a supporter window of a market as its credit does,
// the renewal and its Pro marker, paid to paidEnd. Returns its store handle.
func runningPlanWindow(
	t testing.TB,
	ctx context.Context,
	networkId server.Id,
	market string,
	start time.Time,
	paidEnd time.Time,
	grace time.Duration,
	revenue model.NanoCents,
) string {
	handle := "synthetic-" + market + "-" + server.NewId().String()
	renewal := &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            paidEnd.Add(grace),
		NetRevenue:         revenue,
		SubscriptionMarket: market,
		PaidEndTime:        &paidEnd,
	}
	if market == model.SubscriptionMarketGoogle {
		renewal.PurchaseToken = handle
	} else {
		renewal.TransactionId = handle
	}
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, renewal), nil)
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId:         networkId,
		StartTime:         start,
		EndTime:           paidEnd.Add(grace),
		SubsidyNetRevenue: revenue,
		Pro:               true,
	})
	return handle
}

// The invoices the network holds, on both coin rails.
func runningPlanInvoiceCount(t testing.TB, ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT
					(SELECT count(*) FROM crypto_payment_intent WHERE network_id = $1) +
					(SELECT count(*) FROM solana_payment_intent WHERE network_id = $1)
			`,
			networkId,
		).Scan(&count))
	})
	return
}

// The Pro markers of the network over exactly one window.
func runningPlanMarkerCount(t testing.TB, ctx context.Context, networkId server.Id, start time.Time, end time.Time) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM transfer_balance WHERE network_id = $1 AND pro AND start_time = $2 AND end_time = $3`,
			networkId,
			start,
			end,
		).Scan(&count))
	})
	return
}

// A coin plan is refused beside each plan that renews, on the invoice route and
// on the older USDC quote, with nothing written and no address or amount in the
// answer. A store that can't be asked is answered with a retry, not as a plan that
// renews. A data pack and a gift year still sell. Before, each was sold, and the
// customer paid for the same days twice.
func TestCoinPlanIsRefusedWhileAnotherPlanRenews(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		giftPurchaseTestConfig(t)
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		fakeStripe := installRunningPlanStripe(t)
		states := runningPlanStoreStates(t)
		yes := true
		now := server.NowUtc().Truncate(time.Microsecond)
		start, paidEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		window := func(networkId server.Id, market string, revenue model.NanoCents) string {
			return runningPlanWindow(t, ctx, networkId, market, start, paidEnd, manualPaymentGracePeriod, revenue)
		}
		paid := model.UsdToNanoCents(5)

		for _, entry := range []struct {
			name    string
			code    string
			message string
			plan    func(networkId server.Id)
		}{
			{"a card plan of a web checkout, which has no customer on file", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				invoiceId := window(networkId, model.SubscriptionMarketStripe, paid)
				fakeStripe.setInvoice(invoiceId, runningPlanSub("cus_checkout", "active", nil))
			}},
			{"a card plan paid before its webhook landed", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				customerId := "cus_" + networkId.String()
				connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
				fakeStripe.setCustomer(customerId, runningPlanSub(customerId, "active", nil))
			}},
			{"a card plan Stripe can't be asked about", PurchaseErrorCodeStartFailed, purchaseStartFailedMessage, func(networkId server.Id) {
				// an invoice the synthetic Stripe does not have
				window(networkId, model.SubscriptionMarketStripe, paid)
			}},
			{"an App Store plan", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketApple, paid)] = &subscriptionStoreState{Active: true, AutoRenew: &yes}
			}},
			{"an App Store plan whose renewal the store left out", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketApple, paid)] = &subscriptionStoreState{Active: true}
			}},
			{"an App Store plan the store can't be asked about", PurchaseErrorCodeStartFailed, purchaseStartFailedMessage, func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketApple, paid)
			}},
			{"a card plan to be canceled for a date after its period", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe, paid), runningPlanSub("cus_later", "active", map[string]any{
					"cancel_at": paidEnd.Add(runningPlanTestDay).Unix(), "current_period_end": paidEnd.Unix(),
				}))
			}},
			{"a card plan that renews beside an App Store plan that can't be asked about", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketApple, paid)
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe, paid), runningPlanSub("cus_beside", "active", nil))
			}},
			{"a Google Play plan the store can't be asked about", PurchaseErrorCodeStartFailed, purchaseStartFailedMessage, func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketGoogle, paid)
			}},
			{"a Google Play plan", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketGoogle, paid)] = &subscriptionStoreState{Active: true, AutoRenew: &yes}
			}},
			{"a card plan that renews beside a trial of another card plan", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				customerId := "cus_" + networkId.String()
				connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
				fakeStripe.setCustomer(customerId, runningPlanSub(customerId, "trialing", nil), runningPlanSub(customerId, "active", nil))
			}},
			{"a plan paid with Gamma", PurchaseErrorCodeAlreadySubscribed, oneTimePlanRenewsMessage, func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketGamma, paid)
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
				})
			}},
		} {
			cryptoTestResetLimiters()
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "runningplan-"+server.NewId().String())
			entry.plan(networkId)

			invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if invoice.Error == nil || invoice.Error.Code != entry.code || invoice.Error.Message != entry.message {
				t.Fatalf("a coin year beside %s answered %+v, want %s: %s", entry.name, invoice.Error, entry.code, entry.message)
			}
			connect.AssertEqual(t, invoice.Address, "")
			connect.AssertEqual(t, invoice.Amount, "")

			quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: solanaSyntheticReference(networkId.String()), Plan: model.SolanaPlanMonthly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if quote.Error == nil || quote.Error.Code != entry.code || quote.Error.Message != entry.message {
				t.Fatalf("a USDC month beside %s answered %+v, want %s: %s", entry.name, quote.Error, entry.code, entry.message)
			}
			connect.AssertEqual(t, quote.AmountUsd, float64(0))
			connect.AssertEqual(t, quote.Recipient, "")
			connect.AssertEqual(t, runningPlanInvoiceCount(t, ctx, networkId), 0)

			pack, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, ItemId: StripeItemData1Tib}, clientSession)
			connect.AssertEqual(t, err, nil)
			if pack.Error != nil {
				t.Fatalf("a data pack beside %s answered %+v, want an invoice", entry.name, pack.Error)
			}
			giftPurchaseTestResetLimiters()
			gift, err := GiftCryptoIntent(&GiftCryptoIntentArgs{
				GiftPurchaseArgs: GiftPurchaseArgs{Quantity: 1, Email: "buyer@synthetic.example"},
				Asset:            model.CryptoAssetUsdcSolana,
			}, clientSession)
			connect.AssertEqual(t, err, nil)
			if gift.Error != nil {
				t.Fatalf("a gift year beside %s answered %+v, want an invoice", entry.name, gift.Error)
			}
		}
	})
}

// A coin plan sells beside every plan that charges nothing again, beside a free
// trial, and to a network with none.
func TestCoinPlanSellsBesideAPlanThatDoesNotRenew(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		fakeStripe := installRunningPlanStripe(t)
		states := runningPlanStoreStates(t)
		yes, no := true, false
		now := server.NowUtc().Truncate(time.Microsecond)
		start, paidEnd := now.Add(-10*runningPlanTestDay), now.Add(20*runningPlanTestDay)
		window := func(networkId server.Id, market string) string {
			return runningPlanWindow(t, ctx, networkId, market, start, paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		}
		trialWindow := func(networkId server.Id, market string) string {
			return runningPlanWindow(t, ctx, networkId, market, start, paidEnd, manualPaymentGracePeriod, 0)
		}
		customer := func(networkId server.Id, subs ...map[string]any) {
			customerId := "cus_" + networkId.String()
			connect.AssertEqual(t, model.CreateStripeCustomerForNetwork(ctx, networkId, customerId), nil)
			fakeStripe.setCustomer(customerId, subs...)
		}

		for _, entry := range []struct {
			name string
			plan func(networkId server.Id)
		}{
			{"no plan", func(networkId server.Id) {}},
			{"a card plan canceled for its period end", func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_canceling", "active", map[string]any{"cancel_at_period_end": true}))
			}},
			{"a card trial", func(networkId server.Id) {
				fakeStripe.setInvoice(trialWindow(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_trial", "trialing", nil))
			}},
			{"a card trial Stripe can't be asked about", func(networkId server.Id) {
				trialWindow(networkId, model.SubscriptionMarketStripe)
			}},
			{"an App Store trial", func(networkId server.Id) {
				states[trialWindow(networkId, model.SubscriptionMarketApple)] = &subscriptionStoreState{Active: true, AutoRenew: &yes, Trial: &SubscriptionTrial{EndTime: paidEnd}}
			}},
			{"a Google Play trial", func(networkId server.Id) {
				states[trialWindow(networkId, model.SubscriptionMarketGoogle)] = &subscriptionStoreState{Active: true, AutoRenew: &yes, Trial: &SubscriptionTrial{EndTime: paidEnd}}
			}},
			{"a Google Play trial the store can't be asked about", func(networkId server.Id) {
				trialWindow(networkId, model.SubscriptionMarketGoogle)
			}},
			{"a free trial canceled for its end", func(networkId server.Id) {
				fakeStripe.setInvoice(trialWindow(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_trialcanceled", "trialing", map[string]any{"cancel_at_period_end": true}))
			}},
			{"a card plan canceled for the date its period ends", func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_dated", "active", map[string]any{
					"cancel_at": paidEnd.Unix(), "items": map[string]any{"data": []map[string]any{{"current_period_end": paidEnd.Unix()}}},
				}))
			}},
			{"a card window whose invoice billed no subscription", func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe), nil)
			}},
			{"a card window whose invoice Stripe doesn't have", func(networkId server.Id) {
				fakeStripe.setInvoiceStatus(window(networkId, model.SubscriptionMarketStripe), http.StatusNotFound)
			}},
			{"an App Store plan Apple doesn't know", func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketApple)] = nil
			}},
			{"a family member's copy of an App Store plan", func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketAppleFamily)
			}},
			{"a card plan that is over", func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_over", "canceled", nil))
			}},
			{"a card plan whose payment failed, with its notice", func(networkId server.Id) {
				invoiceId := window(networkId, model.SubscriptionMarketStripe)
				fakeStripe.setInvoice(invoiceId, runningPlanSub("cus_failing", "active", nil))
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordStripeInvoicePaymentFailureInTx(ctx, tx, &model.StripeInvoicePaymentFailure{
						InvoiceId:      "in_failing_" + networkId.String(),
						NetworkId:      networkId,
						CustomerId:     "cus_failing",
						SubscriptionId: "sub_failing",
						AttemptCount:   1,
					}, now.Add(-time.Hour))
				})
			}},
			{"a card plan Stripe is retrying", func(networkId server.Id) {
				fakeStripe.setInvoice(window(networkId, model.SubscriptionMarketStripe), runningPlanSub("cus_retrying", "past_due", nil))
			}},
			{"a payment sheet left without a card", func(networkId server.Id) {
				customer(networkId, runningPlanSub("cus_sheet", "trialing", map[string]any{
					"default_payment_method": nil,
					"metadata":               map[string]any{stripeMetadataPaymentSheet: stripePaymentSheetPending},
				}))
			}},
			{"a payment sheet whose card was refused", func(networkId server.Id) {
				customer(networkId, runningPlanSub("cus_refused", "trialing", map[string]any{
					"metadata": map[string]any{
						stripeMetadataPaymentSheet: stripePaymentSheetPending,
						stripeMetadataCardCheck:    stripeCardCheckDeclined,
					},
				}))
			}},
			{"an App Store plan with its renewal off", func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketApple)] = &subscriptionStoreState{Active: true, AutoRenew: &no, CancelAtPeriodEnd: true}
			}},
			{"an App Store plan the store is retrying", func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketApple)] = &subscriptionStoreState{Active: true, AutoRenew: &yes, Retrying: true}
			}},
			{"a Google Play plan the store is retrying", func(networkId server.Id) {
				states[window(networkId, model.SubscriptionMarketGoogle)] = &subscriptionStoreState{Active: true, AutoRenew: &yes, Retrying: true}
			}},
			{"a plan paid with Gamma, its renewal off", func(networkId server.Id) {
				window(networkId, model.SubscriptionMarketGamma)
				server.Tx(ctx, func(tx server.PgTx) {
					model.RecordGammaAccountPaymentInTx(tx, ctx, networkId, gammaTestColdkey, model.SolanaPlanYearly, model.PriceTierStandard, now)
				})
				cryptoDbExec(ctx, `UPDATE gamma_account SET auto_renew = false WHERE network_id = $1`, networkId)
			}},
			{"a coin year", func(networkId server.Id) { window(networkId, model.SubscriptionMarketMonero) }},
			{"a gift year", func(networkId server.Id) { window(networkId, model.SubscriptionMarketGift) }},
			{"a manual grant", func(networkId server.Id) { window(networkId, model.SubscriptionMarketManual) }},
			{"an agent's x402 month", func(networkId server.Id) { window(networkId, model.SubscriptionMarketX402) }},
		} {
			cryptoTestResetLimiters()
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "endingplan-"+server.NewId().String())
			entry.plan(networkId)

			invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if invoice.Error != nil || invoice.Address == "" || invoice.Amount == "" {
				t.Fatalf("a coin year beside %s answered %+v, want an invoice", entry.name, invoice.Error)
			}
			quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: solanaSyntheticReference(networkId.String()), Plan: model.SolanaPlanMonthly}, clientSession)
			connect.AssertEqual(t, err, nil)
			if quote.Error != nil || quote.AmountUsd <= 0 {
				t.Fatalf("a USDC month beside %s answered %+v, want a quote", entry.name, quote.Error)
			}
		}

		// a customer on file and a Stripe that is down: no window covers the
		// network, so nothing says a plan renews
		cryptoTestResetLimiters()
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "stripedown-"+server.NewId().String())
		customer(networkId)
		fakeStripe.setDown()
		invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, invoice.Error, (*CryptoPaymentError)(nil))
	})
}

// An invoice made before a card plan began: it is not handed out again, and a
// new quote is refused, while its status still answers and a payment of the
// amount already given is credited. The year starts where the card period ends,
// so its days are bought once; before, it started at the payment.
func TestCoinInvoicePaidAfterACardPlanBeganStartsAfterIt(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		fakeStripe := installRunningPlanStripe(t)
		runningPlanStoreStates(t)
		solanaTestAmountSuffixes(t, 401, 402)
		webhookSession := session.Testing_CreateClientSession(ctx, nil)
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "coinaftercard")

		args := &CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}
		invoice, err := CreateCryptoPaymentIntent(args, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, invoice.Error, (*CryptoPaymentError)(nil))
		oldReference := solanaSyntheticReference("coinaftercard-old")
		quote, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: oldReference, Plan: model.SolanaPlanMonthly}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, quote.Error, (*SolanaPaymentIntentError)(nil))

		// the card plan begins
		now := server.NowUtc().Truncate(time.Microsecond)
		paidEnd := now.Add(20 * runningPlanTestDay)
		cardInvoiceId := runningPlanWindow(t, ctx, networkId, model.SubscriptionMarketStripe, now.Add(-10*runningPlanTestDay), paidEnd, manualPaymentGracePeriod, model.UsdToNanoCents(5))
		fakeStripe.setInvoice(cardInvoiceId, runningPlanSub("cus_coinaftercard", "active", nil))

		again, err := CreateCryptoPaymentIntent(args, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.Error != nil && again.Error.Code == PurchaseErrorCodeAlreadySubscribed, true)
		requote, err := CryptoPaymentRequote(&CryptoPaymentRequoteArgs{IntentId: invoice.IntentId, StatusToken: invoice.StatusToken}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, requote.Error != nil && requote.Error.Code == PurchaseErrorCodeAlreadySubscribed, true)
		connect.AssertEqual(t, requote.Amount, "")
		status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: invoice.IntentId, StatusToken: invoice.StatusToken}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, status.Status, CryptoPaymentStatusPending)

		// the year is paid, then the older quote's month: one after the other
		// behind the card period
		webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(invoice.Memo, "sig-coinaftercard-year", 40.000401)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		year := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, year.count, 1)
		yearPaidEnd := paidEnd.Add(SubscriptionYearDuration)
		connect.AssertEqual(t, year.startTime.Equal(paidEnd), true)
		connect.AssertEqual(t, year.endTime.Equal(yearPaidEnd.Add(manualPaymentGracePeriod)), true)
		connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, year.startTime, year.endTime), 1)

		webhook, err = HeliusWebhook([]*SolanaTransaction{solanaTestPayment(oldReference, "sig-coinaftercard-month", quote.AmountUsd)}, webhookSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
		month := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana)
		connect.AssertEqual(t, month.count, 2)
		connect.AssertEqual(t, month.startTime.Equal(yearPaidEnd), true)
		connect.AssertEqual(t, month.endTime.Equal(yearPaidEnd.Add(solanaPlanDuration(model.SolanaPlanMonthly)+manualPaymentGracePeriod)), true)
		connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, month.startTime, month.endTime), 1)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
	})
}

// A coin year starts where the Pro already paid for ends, whoever sold it: a
// second coin year after the first, and one after a gift year. Days nobody paid
// for delay nothing: a trial, a free grant, and the grace past a paid period.
func TestCoinYearStartsWhereThePaidProEnds(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		now := server.NowUtc().Truncate(time.Microsecond)
		paidEnd := now.Add(20 * runningPlanTestDay)

		for i, entry := range []struct {
			name    string
			market  string
			start   time.Time
			paidEnd time.Time
			revenue model.NanoCents
			// the coin year waits for paidEnd
			waits bool
		}{
			{"a coin year", model.SubscriptionMarketZcash, now.Add(-345 * runningPlanTestDay), paidEnd, model.UsdToNanoCents(40), true},
			{"a gift year", model.SubscriptionMarketGift, now.Add(-345 * runningPlanTestDay), paidEnd, 0, true},
			{"an App Store month", model.SubscriptionMarketApple, now.Add(-10 * runningPlanTestDay), paidEnd, model.UsdToNanoCents(5), true},
			{"a card trial", model.SubscriptionMarketStripe, now.Add(-2 * runningPlanTestDay), paidEnd, 0, false},
			{"a free grant", model.SubscriptionMarketManual, now.Add(-2 * runningPlanTestDay), paidEnd, 0, false},
			{"a card month in its grace", model.SubscriptionMarketStripe, now.Add(-40 * runningPlanTestDay), now.Add(-10 * runningPlanTestDay), model.UsdToNanoCents(5), false},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "coinstarts-"+server.NewId().String())
			runningPlanWindow(t, ctx, networkId, entry.market, entry.start, entry.paidEnd, manualPaymentGracePeriod, entry.revenue)

			before := server.NowUtc().Truncate(time.Microsecond)
			plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, int64(900+i))
			credited := cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-coinstarts-"+networkId.String())
			connect.AssertEqual(t, credited.CreditedAt != nil, true)

			year := cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero)
			connect.AssertEqual(t, year.count, 1)
			if entry.waits && !year.startTime.Equal(entry.paidEnd) {
				t.Fatalf("a coin year beside %s starts %s, want %s", entry.name, year.startTime, entry.paidEnd)
			}
			if !entry.waits && (year.startTime.Before(before) || server.NowUtc().Before(year.startTime)) {
				t.Fatalf("a coin year beside %s starts %s, want its payment", entry.name, year.startTime)
			}
			connect.AssertEqual(t, year.endTime.Sub(year.startTime), SubscriptionYearDuration+manualPaymentGracePeriod)
			connect.AssertEqual(t, runningPlanMarkerCount(t, ctx, networkId, year.startTime, year.endTime), 1)
			connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		}
	})
}

// What each store calls a failed renewal it is retrying: the coin refusal lets
// those through, and a plain active subscription is none.
func TestSubscriptionStoreStateRetrying(t *testing.T) {
	for status, retrying := range map[string]bool{
		"active":   false,
		"trialing": false,
		"past_due": true,
		"unpaid":   true,
		"canceled": false,
	} {
		if state := stripeSubscriptionState(&stripeCustomerSubscription{Id: "sub_synthetic", Status: status}); state.Retrying != retrying {
			t.Errorf("Stripe status %s: retrying = %t, want %t", status, state.Retrying, retrying)
		}
	}
	for playState, retrying := range map[string]bool{
		"SUBSCRIPTION_STATE_ACTIVE":          false,
		"SUBSCRIPTION_STATE_IN_GRACE_PERIOD": true,
		"SUBSCRIPTION_STATE_ON_HOLD":         true,
		"SUBSCRIPTION_STATE_PAUSED":          false,
		"SUBSCRIPTION_STATE_CANCELED":        false,
	} {
		if state := playSubscriptionState(&PlaySubscription{SubscriptionState: playState}); state.Retrying != retrying {
			t.Errorf("Google Play state %s: retrying = %t, want %t", playState, state.Retrying, retrying)
		}
	}
}
