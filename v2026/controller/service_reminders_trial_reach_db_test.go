// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A store trial as its credit path records it: the subscription row (the
// trial and the store's day of slack, the placeholder revenue, the tier and
// the store's country), and on the App Store the ledger row of the free
// transaction. No purchase.completed event from the app.
func insertTrialReachTestStoreTrial(t testing.TB, ctx context.Context, networkId server.Id, market string, trialEnd time.Time) {
	t.Helper()
	start := trialEnd.Add(-14 * 24 * time.Hour)
	transactionId := "trial-" + networkId.String()
	purchaseToken := ""
	if market == model.SubscriptionMarketGoogle {
		purchaseToken = "play-" + networkId.String()
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO subscription_renewal (network_id, subscription_type, start_time, end_time, net_revenue_nano_cents, purchase_token, market, transaction_id, price_tier, country)
				VALUES ($1, 'supporter', $2, $3, 1000000, $4, $5, $6, 'standard', 'US')
			`,
			networkId, start, trialEnd.Add(24*time.Hour), purchaseToken, market, transactionId,
		))
		if market == model.SubscriptionMarketApple {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, price_milliunits, currency)
					VALUES ($1, $2, $3, 'supporter_yearly_26', 0, 'USD')
				`,
				transactionId, server.NewId(), networkId,
			))
		}
	})
}

// The root cause of the reminder's reach (app onboarding review 2026-11-30: 1
// of 110 App Store trials could get it; owner 2026-11-30 decision 1), against
// the database: the daily task found App Store and Play trials only from the
// app's purchase.completed{trial}, which the App Store build 2026.8.17 never
// sends. An App Store trial and a Play trial that only their subscription
// rows show must each get the reminder.
func TestServiceRemindersReachStoreTrialsTheAppNeverReported(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{ServiceReminders: model.ReengagementServiceRemindersConfig{
			TrialEnding:       true,
			TrialEndingStores: []string{model.OnboardingStoreApple, model.OnboardingStorePlay},
		}})()

		now := server.NowUtc()
		// inside the notice window whatever the time of day: two and a half
		// days from today's start
		trialEnd := dayStart(now).Add(2*24*time.Hour + 12*time.Hour)
		apple := server.NewId()
		model.Testing_CreateNetwork(ctx, apple, "synthetic-reach-apple", server.NewId())
		insertTrialReachTestStoreTrial(t, ctx, apple, model.SubscriptionMarketApple, trialEnd)
		play := server.NewId()
		model.Testing_CreateNetwork(ctx, play, "synthetic-reach-play", server.NewId())
		insertTrialReachTestStoreTrial(t, ctx, play, model.SubscriptionMarketGoogle, trialEnd)

		if _, err := ServiceReminders(&ServiceRemindersArgs{}, owner); err != nil {
			t.Fatal(err)
		}
		notified := model.NetworksWithAccountMessageSince(ctx, (&TrialEndingTemplate{}).Name(), []server.Id{apple, play}, now.Add(-time.Hour))
		if !notified[apple] {
			t.Fatal("the App Store trial the app never reported got no reminder")
		}
		if !notified[play] {
			t.Fatal("the Play trial the app never reported got no reminder")
		}
	})
}
