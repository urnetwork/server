//go:build sidecar_pending

package controller

// POST /network/team-checkout against a fake Stripe (QUOTA-M6-02), on Postgres with MG6: the
// session it creates and each refusal. The role gate is the route's, in
// api/route_team_checkout_db_test.go.

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Sets the clock Team checkout reads until the returned restore function runs.
func testSetTeamCheckoutNow(now time.Time) func() {
	previous := teamCheckoutNow
	teamCheckoutNow = func() time.Time { return now }
	return func() { teamCheckoutNow = previous }
}

func TestTeamCheckoutConcurrentStartsAndPendingLifetime(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		now := time.Date(2026, 11, 10, 23, 58, 0, 0, time.UTC)
		defer testSetTeamCheckoutNow(now)()
		ready := make(chan struct{}, 2)
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var lookups atomic.Int32
		env.afterCheckoutList = func() {
			if lookups.Add(1) <= 2 {
				ready <- struct{}{}
				<-release
			}
		}
		type answer struct {
			result *TeamCheckoutResult
			err    error
		}
		answers := make(chan answer, 2)
		for range 2 {
			go func() {
				result, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
				answers <- answer{result, err}
			}()
		}
		for range 2 {
			select {
			case <-ready:
			case early := <-answers:
				t.Fatalf("checkout returned before reading pending sessions: %+v %v", early.result, early.err)
			}
		}
		unblock()
		var firstId string
		for range 2 {
			a := <-answers
			if a.err != nil || a.result == nil || a.result.Error != nil || a.result.SessionId == "" {
				t.Fatalf("concurrent checkout: %+v %v", a.result, a.err)
			}
			if firstId == "" {
				firstId = a.result.SessionId
			}
			connect.AssertEqual(t, a.result.SessionId, firstId)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
		requireTeamCheckoutEvents(t, ctx, clientSession, 1)
		customerId, err := model.GetStripeCustomer(clientSession)
		if err != nil || customerId == nil || *customerId != env.postedCheckoutForms()[0].Get("customer") {
			t.Fatalf("checkout used a different customer for network %s", networkId)
		}
		// A full 59 minutes later, across UTC midnight, the same session is still payable.
		restore := testSetTeamCheckoutNow(now.Add(59 * time.Minute))
		retry, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
		if err != nil || retry.Error != nil || retry.SessionId != firstId {
			t.Fatalf("pending retry: %+v %v", retry, err)
		}
		other, err := TeamCheckout(&TeamCheckoutArgs{UiMode: StripeUiModeEmbedded}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, other.Error.Code, PurchaseErrorCodeCheckoutUnavailable)
		restore()
		// Stripe expired the first session. One new generation can now be created.
		defer testSetTeamCheckoutNow(now.Add(time.Hour))()
		next, err := TeamCheckout(&TeamCheckoutArgs{UiMode: StripeUiModeEmbedded}, clientSession)
		if err != nil || next.Error != nil || next.SessionId == firstId || next.ClientSecret == "" {
			t.Fatalf("checkout after expiry: %+v %v", next, err)
		}
		embeddedRetry, err := TeamCheckout(&TeamCheckoutArgs{UiMode: StripeUiModeEmbedded}, clientSession)
		if err != nil || embeddedRetry.Error != nil || embeddedRetry.SessionId != next.SessionId || embeddedRetry.ClientSecret != next.ClientSecret {
			t.Fatalf("retrieving an existing embedded session: %+v %v", embeddedRetry, err)
		}
		// Completion prevents another purchase even before the first invoice's webhook.
		env.stateLock.Lock()
		env.checkouts[1]["status"] = "complete"
		env.checkouts[1]["subscription"] = map[string]any{"id": "sub_synthetic_complete", "status": "active"}
		env.stateLock.Unlock()
		done, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, done.Error.Code, PurchaseErrorCodeAlreadySubscribed)
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 2)
		requireTeamCheckoutEvents(t, ctx, clientSession, 2)

		_, otherNetwork := newTeamStripeTestNetwork(t, ctx)
		env.stateLock.Lock()
		env.loseNextCheckoutResponse = true
		env.stateLock.Unlock()
		recovered, err := TeamCheckout(&TeamCheckoutArgs{}, otherNetwork)
		if err != nil || recovered.Error != nil || recovered.SessionId == "" {
			t.Fatalf("recovering a created session after losing its response: %+v %v", recovered, err)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 3)
		requireTeamCheckoutEvents(t, ctx, otherNetwork, 1)

		// A session made before checkout selected a customer and marked the session.
		legacyId, legacy := newTeamStripeTestNetwork(t, ctx)
		env.stateLock.Lock()
		env.checkouts = append(env.checkouts, map[string]any{
			"id": "cs_synthetic_legacy", "object": "checkout.session", "mode": "subscription", "ui_mode": "hosted",
			"client_reference_id": legacyId.String(), "status": "open", "created": teamCheckoutNow().Unix(), "expires_at": teamCheckoutNow().Add(time.Hour).Unix(),
		})
		env.stateLock.Unlock()
		legacyOpen, err := TeamCheckout(&TeamCheckoutArgs{}, legacy)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, legacyOpen.Error.Code, PurchaseErrorCodeCheckoutUnavailable)
		env.stateLock.Lock()
		env.checkouts[len(env.checkouts)-1]["status"] = "expired"
		env.stateLock.Unlock()
		env.setSubscription("sub_synthetic_legacy_missing_webhook", legacyId, true, "active")
		older, err := TeamCheckout(&TeamCheckoutArgs{}, legacy)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, older.Error.Code, PurchaseErrorCodeAlreadySubscribed)
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 3)
		requireTeamCheckoutEvents(t, ctx, legacy, 0)
	})
}

// Stripe made the session, and neither its answer nor the listing after it came back: nobody was given a checkout, so the
// admin log names none (§7.11). Whoever asks again is handed that session, the first to have it, and the log says so, once.
func TestTeamCheckoutGivenAgainAfterALostAnswerIsInTheAdminLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		_, clientSession := newTeamStripeTestNetwork(t, ctx)
		defer testSetTeamCheckoutNow(time.Date(2026, 11, 10, 14, 30, 0, 0, time.UTC))()
		refuseLists := func(refuse bool) {
			env.stateLock.Lock()
			defer env.stateLock.Unlock()
			env.refuseCheckoutLists = refuse
		}
		// from the last listing before the session is made on
		env.afterCheckoutList = func() { refuseLists(true) }
		env.loseNextCheckoutResponse = true
		lost, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
		if err != nil || lost.Error == nil || lost.Error.Code != PurchaseErrorCodeStartFailed {
			t.Fatalf("a checkout whose answer was lost: %+v %v", lost, err)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
		requireTeamCheckoutEvents(t, ctx, clientSession, 0)

		refuseLists(false)
		var givenId string
		for range 2 {
			given, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
			if err != nil || given.Error != nil || given.SessionId == "" || givenId != "" && given.SessionId != givenId {
				t.Fatalf("asked again: %+v %v, first %q", given, err, givenId)
			}
			givenId = given.SessionId
			connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
			requireTeamCheckoutEvents(t, ctx, clientSession, 1)
		}
	})
}

// Requires count checkouts in the network's admin log, each its own, all given to the session's user.
func requireTeamCheckoutEvents(t testing.TB, ctx context.Context, clientSession *session.ClientSession, count int) {
	t.Helper()
	opened := map[server.Id]bool{}
	events := 0
	for _, event := range model.GetNetworkAdminEvents(ctx, clientSession.ByJwt.NetworkId, 0, 1000) {
		if event.Action != model.AdminEventActionBillingCheckout {
			continue
		}
		events++
		if event.ActorKind != model.AdminEventActorUser || event.ActorId == nil || *event.ActorId != clientSession.ByJwt.UserId ||
			event.TargetKind != model.AdminEventTargetCheckout || event.TargetId == nil {
			t.Fatalf("a checkout's admin event: %+v", event)
		}
		opened[*event.TargetId] = true
	}
	if events != count || len(opened) != count {
		t.Fatalf("%d admin events name %d checkouts, want %d of each", events, len(opened), count)
	}
}

// A checkout creates one subscription session: the base once, transfer overage by its meter, no
// further seat, no storage item while storage is unpriced, expiring in an hour and anchored at
// the first 00:00:00 UTC after that, across a day end and a month end, with the network and the
// team mark on the subscription.
func TestTeamCheckoutCreatesAnAnchoredSession(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)

		for i, c := range []struct {
			now    time.Time
			anchor time.Time
		}{
			{time.Date(2026, 11, 10, 14, 30, 0, 0, time.UTC), time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)},
			// the expiry crosses a day end
			{time.Date(2026, 11, 10, 23, 30, 0, 0, time.UTC), time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)},
			// and a month end
			{time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)},
		} {
			restore := testSetTeamCheckoutNow(c.now)
			result, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
			restore()
			connect.AssertEqual(t, err, nil)
			if result.Error != nil {
				t.Fatalf("checkout refused: %+v", result.Error)
			}
			connect.AssertEqual(t, result.UiMode, StripeUiModeHosted)
			connect.AssertEqual(t, result.CheckoutUrl != "", true)
			connect.AssertEqual(t, result.SessionId != "", true)

			forms := env.postedCheckoutForms()
			connect.AssertEqual(t, len(forms), i+1)
			form := forms[i]
			connect.AssertEqual(t, form.Get("mode"), "subscription")
			connect.AssertEqual(t, form.Get("client_reference_id"), networkId.String())
			connect.AssertEqual(t, form.Get("expires_at"), strconv.FormatInt(c.now.Add(time.Hour).Unix(), 10))
			connect.AssertEqual(t, form.Get("subscription_data[billing_cycle_anchor]"), strconv.FormatInt(c.anchor.Unix(), 10))
			connect.AssertEqual(t, form.Get("subscription_data[metadata][network_id]"), networkId.String())
			connect.AssertEqual(t, form.Get("subscription_data[metadata][team]"), "1")
			// the base once; a metered item takes no quantity
			connect.AssertEqual(t, form.Get("line_items[0][price]"), testTeamPriceBase)
			connect.AssertEqual(t, form.Get("line_items[0][quantity]"), "1")
			connect.AssertEqual(t, form.Get("line_items[1][price]"), testTeamPriceTransfer)
			connect.AssertEqual(t, form.Has("line_items[1][quantity]"), false)
			// a further seat is bought when someone needs it, and storage overage is unpriced: no item
			connect.AssertEqual(t, form.Has("line_items[2][price]"), false)
		}

		// embedded: the client secret and the publishable key
		_, embeddedSession := newTeamStripeTestNetwork(t, ctx)
		result, err := TeamCheckout(&TeamCheckoutArgs{UiMode: StripeUiModeEmbedded}, embeddedSession)
		connect.AssertEqual(t, err, nil)
		if result.Error != nil {
			t.Fatalf("embedded checkout refused: %+v", result.Error)
		}
		connect.AssertEqual(t, result.ClientSecret != "", true)
		connect.AssertEqual(t, result.PublishableKey, "pk_test_team")
		connect.AssertEqual(t, result.CheckoutUrl, "")

		// storage priced: it is drawn from the compute balance, and no item of this subscription sells it
		priced := testTeamPrices()
		priced.StorageGibMonthUsd = 0.02
		restore := model.Testing_SetTeamPrices(priced)
		_, pricedSession := newTeamStripeTestNetwork(t, ctx)
		result, err = TeamCheckout(&TeamCheckoutArgs{}, pricedSession)
		restore()
		connect.AssertEqual(t, err, nil)
		if result.Error != nil {
			t.Fatalf("checkout with storage priced refused: %+v", result.Error)
		}
		forms := env.postedCheckoutForms()
		form := forms[len(forms)-1]
		connect.AssertEqual(t, form.Get("line_items[1][price]"), testTeamPriceTransfer)
		connect.AssertEqual(t, form.Has("line_items[2][price]"), false)
		for name, values := range form {
			if slices.Contains(values, testTeamPriceStorage) {
				t.Errorf("the checkout sells storage in %s", name)
			}
		}
	})
}

// Checkout refuses, and creates no session: before the escrow_draw_order gate is open, for a
// network that is not a team, with no prices configured, with a Stripe price whose amount
// differs from pro.yml's, for a network already paying for Pro or still billed for Team, for a
// client credential and for an unknown ui mode.
func TestTeamCheckoutRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)

		refused := func(code string, clientSession *session.ClientSession, args *TeamCheckoutArgs) {
			t.Helper()
			result, err := TeamCheckout(args, clientSession)
			connect.AssertEqual(t, err, nil)
			if result.Error == nil || result.Error.Code != code {
				t.Fatalf("want %s, got %+v", code, result.Error)
			}
			connect.AssertEqual(t, result.CheckoutUrl, "")
			connect.AssertEqual(t, result.SessionId, "")
			connect.AssertEqual(t, len(env.postedCheckoutForms()), 0)
		}

		// the gate reads off, as it ships: refused
		restoreGate := model.Testing_SetEscrowDrawOrder(false)
		refused(PurchaseErrorCodeCheckoutUnavailable, clientSession, &TeamCheckoutArgs{})
		restoreGate()
		defer model.Testing_SetEscrowDrawOrder(true)()

		refused(PurchaseErrorCodeInvalidRequest, clientSession, &TeamCheckoutArgs{UiMode: "inline"})
		refused(PurchaseErrorCodeInvalidRequest, clientSession, &TeamCheckoutArgs{RedirectOnCompletion: "never"})

		// a personal network
		personalNetworkId := server.NewId()
		personalUserId := server.NewId()
		model.Testing_CreateNetwork(ctx, personalNetworkId, "personal-"+personalNetworkId.String(), personalUserId)
		personalSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: personalUserId})
		refused(TeamCheckoutErrorCodeNotTeam, personalSession, &TeamCheckoutArgs{})

		// a client credential
		clientId := server.NewId()
		clientCredentialSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: clientSession.ByJwt.UserId, ClientId: &clientId})
		if _, err := TeamCheckout(&TeamCheckoutArgs{}, clientCredentialSession); err == nil {
			t.Fatal("a client credential bought a team plan")
		}

		// no team_prices in this env
		previousTeamPrices := stripeTeamPrices
		stripeTeamPrices = func() StripeTeamPrices { return StripeTeamPrices{} }
		refused(PurchaseErrorCodePlanUnavailable, clientSession, &TeamCheckoutArgs{})
		stripeTeamPrices = previousTeamPrices

		// pro.yml names no price
		restore := model.Testing_SetTeamPrices(model.Testing_TeamPrices{})
		refused(PurchaseErrorCodePlanUnavailable, clientSession, &TeamCheckoutArgs{})
		restore()

		// each Stripe price at an amount pro.yml does not name
		for _, differ := range []func() func(){
			func() func() {
				previous := env.prices[testTeamPriceBase]
				env.setPrice(testTeamPriceBase, map[string]any{
					"billing_scheme":      "per_unit",
					"unit_amount":         9900,
					"unit_amount_decimal": "9900",
					"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
				})
				return func() { env.prices[testTeamPriceBase] = previous }
			},
			func() func() {
				previous := env.prices[testTeamPriceSeats]
				env.setPrice(testTeamPriceSeats, map[string]any{
					"billing_scheme":      "per_unit",
					"unit_amount":         1500,
					"unit_amount_decimal": "1500",
					"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "licensed"},
				})
				return func() { env.prices[testTeamPriceSeats] = previous }
			},
			func() func() {
				previous := env.prices[testTeamPriceTransfer]
				env.setPrice(testTeamPriceTransfer, map[string]any{
					"billing_scheme":      "per_unit",
					"unit_amount_decimal": "0.5",
					"recurring":           map[string]any{"interval": "month", "interval_count": 1, "usage_type": "metered", "meter": "mtr_synthetic_transfer"},
				})
				return func() { env.prices[testTeamPriceTransfer] = previous }
			},
		} {
			restore := differ()
			refused(PurchaseErrorCodePlanUnavailable, clientSession, &TeamCheckoutArgs{})
			restore()
		}

		// a price Stripe does not hold: the read fails, and nothing is sold
		previousBase := env.prices[testTeamPriceBase]
		delete(env.prices, testTeamPriceBase)
		refused(PurchaseErrorCodeStartFailed, clientSession, &TeamCheckoutArgs{})
		env.prices[testTeamPriceBase] = previousBase

		// a network already paying for Pro keeps Pro's refusal
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          now.Add(-time.Hour),
				EndTime:            now.Add(24 * time.Hour),
				NetRevenue:         model.UsdToNanoCents(5),
				SubscriptionMarket: model.SubscriptionMarketApple,
			}))
		})
		refused(PurchaseErrorCodeAlreadySubscribed, clientSession, &TeamCheckoutArgs{})

		// a team Stripe still bills is never sold a second subscription
		billedNetworkId, billedSession := newTeamStripeTestNetwork(t, ctx)
		env.setSubscription("sub_synthetic_billed", billedNetworkId, true, "active")
		env.setInvoice("in_synthetic_billed", "sub_synthetic_billed", "paid", "subscription_cycle", 10000)
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          billedNetworkId,
				SubscriptionType:   model.SubscriptionTypeTeam,
				StartTime:          now.Add(-40 * 24 * time.Hour),
				EndTime:            now.Add(-10 * 24 * time.Hour),
				NetRevenue:         model.UsdToNanoCents(70),
				SubscriptionMarket: model.SubscriptionMarketStripe,
				TransactionId:      "in_synthetic_billed",
			}))
		})
		refused(PurchaseErrorCodeAlreadySubscribed, billedSession, &TeamCheckoutArgs{})

		// once Stripe reports that subscription ended, the team may buy again
		env.setSubscriptionStatus("sub_synthetic_billed", "canceled")
		result, err := TeamCheckout(&TeamCheckoutArgs{}, billedSession)
		connect.AssertEqual(t, err, nil)
		if result.Error != nil {
			t.Fatalf("checkout after the subscription ended refused: %+v", result.Error)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 1)
	})
}

// §20.5's Becoming Team for a network that converted into a team in place while Stripe still bills
// its Pro (owner decisions 831, 854): checkout sells the Team beside the Pro subscription, names it
// in the Team subscription's metadata and ends nothing, so an abandoned checkout leaves Pro as it
// was; the Team's first paid invoice ends the Pro subscription once, prorated and invoiced at once
// so Stripe credits its unused time to the customer's balance, and neither a redelivery nor a
// later invoice ends it, or credits it, again; a Pro bought in another market keeps Pro's refusal.
func TestTeamCheckoutCreditsTheProSubscriptionOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		periods := newTestTeamPeriods()
		const pro = "sub_synthetic_converted_pro"
		const team = "sub_synthetic_converted_team"
		env.setSubscription(pro, networkId, false, "active")
		env.setInvoice("in_synthetic_converted_pro", pro, "paid", "subscription_cycle", 500)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          now.Add(-10 * 24 * time.Hour),
				EndTime:            now.Add(20 * 24 * time.Hour),
				NetRevenue:         model.UsdToNanoCents(5),
				SubscriptionMarket: model.SubscriptionMarketStripe,
				TransactionId:      "in_synthetic_converted_pro",
			}))
		})

		result, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error != nil {
			t.Fatalf("checkout beside the Pro refused: %+v", result.Error)
		}
		forms := env.postedCheckoutForms()
		connect.AssertEqual(t, len(forms), 1)
		connect.AssertEqual(t, forms[0].Get("subscription_data[metadata][pro_credit_subscription]"), pro)
		connect.AssertEqual(t, forms[0].Get("subscription_data[metadata][network_id]"), networkId.String())
		// nothing ends before the Team is paid
		connect.AssertEqual(t, env.confirmedCancellations()[pro], 0)

		// the Team's first invoice is paid, and delivered twice
		env.setSubscription(team, networkId, true, "active")
		env.setSubscriptionProCredit(team, pro)
		env.setInvoice(
			"in_synthetic_converted_first", team, "paid", "subscription_create", 139,
			testTeamInvoiceLine(team, testTeamPriceBase, 139, periods.firstStart, periods.anchor),
		)
		restore := testSetStripeDunningNow(periods.firstStart.Add(time.Minute))
		for range 2 {
			env.deliverInvoiceEvent(t, clientSession, "invoice.paid", "in_synthetic_converted_first")
		}
		restore()
		connect.AssertEqual(t, env.confirmedCancellations()[pro], 1)
		connect.AssertEqual(t, env.confirmedCancellations()[team], 0)
		queries := env.cancellationQueriesOf(pro)
		connect.AssertEqual(t, len(queries), 1)
		connect.AssertEqual(t, queries[0].Get("prorate"), "true")
		connect.AssertEqual(t, queries[0].Get("invoice_now"), "true")
		connect.AssertEqual(t, len(testTeamRenewals(t, ctx, networkId, model.SubscriptionTypeTeam)), 1)

		// a later invoice ends nothing more
		setTestTeamCycleInvoice(env, periods, team, "in_synthetic_converted_cycle", "paid")
		restore = testSetStripeDunningNow(periods.anchor.Add(time.Minute))
		env.deliverInvoiceEvent(t, clientSession, "invoice.paid", "in_synthetic_converted_cycle")
		restore()
		connect.AssertEqual(t, env.confirmedCancellations()[pro], 1)

		// a Team subscription naming another network's subscription ends none
		otherNetworkId, otherSession := newTeamStripeTestNetwork(t, ctx)
		const otherPro = "sub_synthetic_other_pro"
		const otherTeam = "sub_synthetic_other_team"
		env.setSubscription(otherPro, networkId, false, "active")
		env.setSubscription(otherTeam, otherNetworkId, true, "active")
		env.setSubscriptionProCredit(otherTeam, otherPro)
		env.setInvoice(
			"in_synthetic_other_first", otherTeam, "paid", "subscription_create", 139,
			testTeamInvoiceLine(otherTeam, testTeamPriceBase, 139, periods.firstStart, periods.anchor),
		)
		restore = testSetStripeDunningNow(periods.firstStart.Add(time.Minute))
		result2, err := StripeWebhook(stripeWebhookEvent(t, "invoice.paid", map[string]any{
			"id": "in_synthetic_other_first", "object": "invoice", "total": 139, "currency": "usd",
			"billing_reason": "subscription_create", "status": "paid", "customer": "cus_synthetic_" + otherTeam,
		}), otherSession)
		restore()
		if err == nil && result2 != nil {
			t.Fatalf("a Team crediting another network's subscription was credited: %+v", result2)
		}
		connect.AssertEqual(t, env.confirmedCancellations()[otherPro], 0)
	})
}

// A Pro bought in another market than Stripe keeps Pro's refusal of a Team checkout: its credit is
// that market's track's (§20.5's Becoming Team), and nothing is sold beside it meanwhile.
func TestTeamCheckoutKeepsAnotherMarketsProRefusal(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newTeamStripeTestEnv(t)
		defer model.Testing_SetEscrowDrawOrder(true)()
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          now.Add(-time.Hour),
				EndTime:            now.Add(24 * time.Hour),
				NetRevenue:         model.UsdToNanoCents(5),
				SubscriptionMarket: model.SubscriptionMarketGoogle,
			}))
		})
		result, err := TeamCheckout(&TeamCheckoutArgs{}, clientSession)
		connect.AssertEqual(t, err, nil)
		if result.Error == nil || result.Error.Code != PurchaseErrorCodeAlreadySubscribed {
			t.Fatalf("want already_subscribed, got %+v", result.Error)
		}
		connect.AssertEqual(t, len(env.postedCheckoutForms()), 0)
	})
}
