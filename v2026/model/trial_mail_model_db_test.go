package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The trial emails' reads against the database (owner 2026-11-30 decision 1).
// The App Store trial below has its subscription row and its ledger row and
// no purchase.completed event from the app, as every trial of the App Store
// build 2026.8.17 has: the reads must find it (the reminder's reach), and
// leave out the Stripe invoice the reconcile credited before the card check.
func TestTrialMailReadsFindAStoreTrialWithoutAppEvent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		start := now.Add(-12 * day)

		apple := server.NewId()
		appleTransaction := "apple-trial-" + apple.String()
		insertRenewal := func(networkId server.Id, market string, transactionId string, purchaseToken string, startTime time.Time, endTime time.Time, paidEnd *time.Time, revenue int64) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO subscription_renewal (network_id, subscription_type, start_time, end_time, net_revenue_nano_cents, purchase_token, market, transaction_id, paid_end_time, price_tier)
						VALUES ($1, 'supporter', $2, $3, $4, $5, $6, $7, $8, 'standard')
					`,
					networkId, startTime, endTime, revenue, purchaseToken, market, transactionId, paidEnd,
				))
			})
		}
		insertRenewal(apple, SubscriptionMarketApple, appleTransaction, "", start, start.Add(15*day), nil, 1_000_000)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, price_milliunits, currency)
					VALUES ($1, $2, $3, 'supporter_yearly_26', 0, 'USD')
				`,
				appleTransaction, server.NewId(), apple,
			))
		})

		play := server.NewId()
		insertRenewal(play, SubscriptionMarketGoogle, "GPA.synthetic", "play-"+play.String(), start, start.Add(15*day), nil, 1_000_000)

		stripe := server.NewId()
		stripeEnd := start.Add(14 * day)
		insertRenewal(stripe, SubscriptionMarketStripe, "in_trial_"+stripe.String(), "", start, stripeEnd.Add(30*day), &stripeEnd, 0)

		// an abandoned payment sheet the reconcile credited before the card
		// check: not a trial
		phantom := server.NewId()
		phantomInvoice := "in_phantom_" + phantom.String()
		insertRenewal(phantom, SubscriptionMarketStripe, phantomInvoice, "", start, stripeEnd.Add(30*day), &stripeEnd, 0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO payment_reconciliation_event (event_id, run_id, store, network_id, action, evidence, event_time, dry_run)
					VALUES ($1, $2, 'stripe', $3, 'credited', $4, '2026-11-10 12:00:00', false)
				`,
				server.NewId(), server.NewId(), phantom, phantomInvoice,
			))
		})

		rows := ListTrialRenewalRows(ctx, []string{SubscriptionMarketApple, SubscriptionMarketGoogle, SubscriptionMarketStripe}, now.Add(-45*day), now, 50000)
		found := map[server.Id]*TrialWindow{}
		for _, trial := range ClassifyTrialWindows(rows) {
			found[trial.NetworkId] = trial
		}
		if trial := found[apple]; trial == nil || trial.Store != OnboardingStoreApple || trial.PriceTier != "standard" {
			t.Fatalf("the App Store trial without an app event is not found: %+v", trial)
		}
		if trial := found[play]; trial == nil || trial.Store != OnboardingStorePlay {
			t.Fatalf("the Play trial is not found: %+v", trial)
		}
		if trial := found[stripe]; trial == nil || !trial.EndTime.Equal(stripeEnd) {
			t.Fatalf("the Stripe trial is not found: %+v", trial)
		}
		if found[phantom] != nil {
			t.Fatalf("the reconcile-credited sheet is a trial: %+v", found[phantom])
		}

		// one free trial per account: the same trials, asked for by network. The
		// Play credit writes the paid end, and a window without it says nothing
		if NetworkHadFreeTrial(ctx, play) {
			t.Fatal("a Play window that may have been cut counts as a trial")
		}
		playEnd := start.Add(14 * day)
		played := server.NewId()
		insertRenewal(played, SubscriptionMarketGoogle, "GPA.synthetic.2", "play-"+played.String(), start, start.Add(15*day), &playEnd, 1_000_000)
		for name, entry := range map[string]struct {
			networkId server.Id
			want      bool
		}{
			"App Store": {apple, true},
			"Play":      {played, true},
			"Stripe":    {stripe, true},
			"sheet":     {phantom, false},
			"no Pro":    {server.NewId(), false},
		} {
			if got := NetworkHadFreeTrial(ctx, entry.networkId); got != entry.want {
				t.Fatalf("%s: had a free trial = %t, want %t", name, got, entry.want)
			}
		}

		// the outbox and failure lookups
		if NetworksWithOpenStripePaymentFailure(ctx, []server.Id{stripe})[stripe] {
			t.Fatal("no failure recorded yet")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO stripe_invoice_payment_failure (invoice_id, network_id, customer_id, subscription_id, hosted_invoice_url, attempt_count, first_fail_time, last_fail_time)
					VALUES ($1, $2, 'cus_x', 'sub_x', '', 1, $3, $3)
				`,
				"in_first_"+stripe.String(), stripe, now,
			))
		})
		if !NetworksWithOpenStripePaymentFailure(ctx, []server.Id{stripe, apple})[stripe] {
			t.Fatal("the open failure is not found")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			AddAccountMessageInTx(ctx, tx, &AccountMessageArgs{
				Key:          "trial_ending/" + apple.String() + "/1",
				NetworkId:    &apple,
				UserAuth:     "trial@example.com",
				TemplateName: "trial_ending",
				TemplateJson: `{}`,
			})
		})
		notified := NetworksWithAccountMessageSince(ctx, "trial_ending", []server.Id{apple, play}, now.Add(-14*day))
		if !notified[apple] || notified[play] {
			t.Fatalf("notified = %v", notified)
		}
	})
}
