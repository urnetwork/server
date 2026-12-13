package model

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
)

// Stream T's scan finds a network's first free Pro trial on every store, as
// the subscription metrics classify one, and only for a mailable network that
// never had a trial episode; the step's read of the trial agrees with the
// pure classification (reengagement.TrialWindowEnd) on the end of the free period.
func TestListTrialStartsForReengagement(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		day := 24 * time.Hour
		now := server.NowUtc().UTC().Truncate(time.Second)
		windowTo := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(-day)
		windowFrom := windowTo.Add(-day)
		start := windowFrom.Add(10 * time.Hour)

		mailable := func(email string) server.Id {
			networkId, userId := server.NewId(), server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`, networkId, "trial-"+networkId.String(), userId))
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user (user_id, user_name, auth_type, user_auth, verified) VALUES ($1, 'trial', 'password', $2, true)`, userId, email))
			})
			return networkId
		}
		renewal := func(networkId server.Id, market string, transactionId string, purchaseToken string, start time.Time, end time.Time, revenue NanoCents, paidEnd *time.Time) {
			t.Helper()
			if err := AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				SubscriptionMarket: market,
				StartTime:          start,
				EndTime:            end,
				NetRevenue:         revenue,
				TransactionId:      transactionId,
				PurchaseToken:      purchaseToken,
				PaidEndTime:        paidEnd,
			}); err != nil {
				t.Fatalf("add renewal: %v", err)
			}
		}
		appleLedger := func(networkId server.Id, transactionId string, priceMilliunits int64) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx,
					`INSERT INTO apple_subscription_transaction (transaction_id, notification_uuid, network_id, product_id, price_milliunits, currency) VALUES ($1, $2, $3, 'supporter_yearly_26', $4, 'USD')`,
					transactionId, server.NewId(), networkId, priceMilliunits,
				))
			})
		}
		at := func(d time.Time) *time.Time { return &d }

		// a Stripe trial: $0, its paid period 14 days, the window 30 days of grace past it
		stripeTrial := mailable("stripe-trial@example.com")
		renewal(stripeTrial, SubscriptionMarketStripe, "in_trial_"+stripeTrial.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))
		// an App Store trial: the marker revenue, a ledger price of 0
		appleTrial := mailable("apple-trial@example.com")
		appleTx := "apple-trial-" + appleTrial.String()
		renewal(appleTrial, SubscriptionMarketApple, appleTx, "", start.Add(time.Hour), start.Add(time.Hour+15*day), UsdToNanoCents(0.01), nil)
		appleLedger(appleTrial, appleTx, 0)
		// a Google Play trial and the two days Play adds, one purchase
		playTrial := mailable("play-trial@example.com")
		token := "play-token-" + playTrial.String()
		renewal(playTrial, SubscriptionMarketGoogle, "", token, start.Add(2*time.Hour), start.Add(2*time.Hour+15*day), UsdToNanoCents(3.5), nil)
		renewal(playTrial, SubscriptionMarketGoogle, "", token, start.Add(2*time.Hour+14*day), start.Add(2*time.Hour+17*day), UsdToNanoCents(3.5), nil)

		// not candidates: a paid year; a trial a day too old; a trial after an
		// earlier Pro; a network with a trial episode; one without an email
		// login; one with product updates off
		paidYear := mailable("paid@example.com")
		renewal(paidYear, SubscriptionMarketStripe, "in_paid_"+paidYear.String(), "", start, start.Add(395*day), UsdToNanoCents(39.99), at(start.Add(365*day)))
		oldTrial := mailable("old@example.com")
		renewal(oldTrial, SubscriptionMarketStripe, "in_old_"+oldTrial.String(), "", windowFrom.Add(-time.Hour), windowFrom.Add(43*day), 0, at(windowFrom.Add(-time.Hour+14*day)))
		secondPro := mailable("second@example.com")
		renewal(secondPro, SubscriptionMarketSolana, "sol_"+secondPro.String(), "", start.Add(-200*day), start.Add(-170*day), UsdToNanoCents(4.99), at(start.Add(-200*day+30*day)))
		renewal(secondPro, SubscriptionMarketStripe, "in_second_"+secondPro.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))
		hadEpisode := mailable("episode@example.com")
		renewal(hadEpisode, SubscriptionMarketStripe, "in_episode_"+hadEpisode.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx,
				`INSERT INTO network_reengagement (network_id, stream, episode, started_at, exit_reason, exited_at) VALUES ($1, $2, 1, $3, 'done', $3)`,
				hadEpisode, reengagement.StreamTrial, now,
			))
		})
		phone := mailable("+14155550199")
		renewal(phone, SubscriptionMarketStripe, "in_phone_"+phone.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))
		optedOut := mailable("optout@example.com")
		renewal(optedOut, SubscriptionMarketStripe, "in_optout_"+optedOut.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO account_preferences (network_id, product_updates) VALUES ($1, false)`, optedOut))
		})

		// a network with no email login whose product-updates address is
		// confirmed: the lapsed and win-back scans mail it, stream T does not
		// (trial mail goes to email logins only)
		productUpdatesAddress := mailable("+14155550123")
		server.Tx(ctx, func(tx server.PgTx) {
			RecordProductUpdatesEmailConsentInTx(tx, ctx, &ProductUpdatesEmail{
				ConsentId:          server.NewId(),
				NetworkId:          productUpdatesAddress,
				Email:              "product-updates-" + productUpdatesAddress.String() + "@example.com",
				ConsentTime:        now,
				ConsentTextVersion: "product_updates_email_1",
			})
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_product_updates_email SET confirm_time = $2 WHERE network_id = $1`, productUpdatesAddress, now))
		})
		if address, ok := GetNetworkMailAddress(ctx, productUpdatesAddress); !ok || !strings.HasPrefix(address, "product-updates-") {
			t.Fatalf("the confirmed address is not the network's mail address: %q %t", address, ok)
		}
		renewal(productUpdatesAddress, SubscriptionMarketStripe, "in_product_updates_"+productUpdatesAddress.String(), "", start, start.Add(44*day), 0, at(start.Add(14*day)))

		found := map[server.Id]*ReengagementTrialStart{}
		for _, trial := range ListTrialStartsForReengagement(ctx, windowFrom, windowTo, 1000) {
			found[trial.NetworkId] = trial
		}
		for _, networkId := range []server.Id{stripeTrial, appleTrial, playTrial} {
			if found[networkId] == nil {
				t.Fatalf("trial %s not found", networkId)
			}
		}
		for _, networkId := range []server.Id{paidYear, oldTrial, secondPro, hadEpisode, phone, optedOut, productUpdatesAddress} {
			if found[networkId] != nil {
				t.Fatalf("network %s is not a candidate: %+v", networkId, found[networkId])
			}
		}
		if found[playTrial].Market != SubscriptionMarketGoogle || !found[playTrial].StartTime.Equal(start.Add(2*time.Hour)) {
			t.Fatalf("play trial start: %+v", found[playTrial])
		}

		// the step's read and the pure classification agree on each free period's end
		wantEnds := map[server.Id]time.Time{
			stripeTrial: start.Add(14 * day),
			appleTrial:  start.Add(time.Hour + 14*day),
			// the latest expiry of the purchase's trial windows: the days Play added
			playTrial: start.Add(2*time.Hour + 16*day),
		}
		for networkId, want := range wantEnds {
			w := GetReengagementTrialWindow(ctx, networkId, windowFrom.Add(-7*day))
			if w == nil || !w.EndTime.Equal(want) || w.Paid {
				t.Fatalf("trial window of %s: %+v, want end %s", networkId, w, want)
			}
		}
		zero := int64(0)
		if end, ok := reengagement.TrialWindowEnd(reengagement.TrialRenewalWindow{Market: "apple", StartTime: start.Add(time.Hour), EndTime: start.Add(time.Hour + 15*day), NetRevenueNanoCents: int64(UsdToNanoCents(0.01)), PriceMilliunits: &zero}); !ok || !end.Equal(wantEnds[appleTrial]) {
			t.Fatalf("pure apple end %s %t", end, ok)
		}
		if end, ok := reengagement.TrialWindowEnd(reengagement.TrialRenewalWindow{Market: "stripe", StartTime: start, EndTime: start.Add(44 * day), PaidEndTime: start.Add(14 * day)}); !ok || !end.Equal(wantEnds[stripeTrial]) {
			t.Fatalf("pure stripe end %s %t", end, ok)
		}

		// a paid window after the trial: converted
		renewal(stripeTrial, SubscriptionMarketStripe, "in_first_year_"+stripeTrial.String(), "", start.Add(14*day), start.Add(409*day), UsdToNanoCents(29.99), at(start.Add(379*day)))
		if w := GetReengagementTrialWindow(ctx, stripeTrial, windowFrom.Add(-7*day)); w == nil || !w.Paid {
			t.Fatalf("converted trial: %+v", w)
		}
		if slices.ContainsFunc(ListTrialStartsForReengagement(ctx, windowFrom, windowTo, 1000), func(trial *ReengagementTrialStart) bool { return trial.NetworkId == hadEpisode }) {
			t.Fatal("a network with a trial episode is listed")
		}
	})
}

// A trial episode sits outside the 180-day cooldown both ways: it opens right
// after another stream's episode ended, and the next episode of another
// stream is not held back by it.
func TestStartNetworkReengagementTrialCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().UTC().Truncate(time.Second)
		networkId := server.NewId()
		cooldownBefore := now.Add(-180 * 24 * time.Hour)
		open := func(stream string, at time.Time) bool {
			next := at.Add(time.Hour)
			return StartNetworkReengagement(ctx, &NetworkReengagement{NetworkId: networkId, Stream: stream, StartedAt: at, NextStep: "x", NextSendAt: &next}, cooldownBefore, at)
		}
		if !open(reengagement.StreamLapsed, now.Add(-10*24*time.Hour)) {
			t.Fatal("first lapsed episode")
		}
		if open(reengagement.StreamTrial, now.Add(-9*24*time.Hour)) {
			t.Fatal("a trial episode opened over an open episode")
		}
		ExitNetworkReengagement(ctx, networkId, reengagement.ExitDone, now.Add(-9*24*time.Hour))
		if !open(reengagement.StreamTrial, now.Add(-8*24*time.Hour)) {
			t.Fatal("the trial episode is held back by the lapsed episode's cooldown")
		}
		ExitNetworkReengagement(ctx, networkId, reengagement.ExitDone, now.Add(-8*24*time.Hour))
		if !open(reengagement.StreamWinback, now) {
			t.Fatal("a win-back episode is held back by the trial episode")
		}
		ExitNetworkReengagement(ctx, networkId, reengagement.ExitDone, now)
		// the cooldown still holds between two episodes of other streams
		if open(reengagement.StreamLapsed, now.Add(time.Minute)) {
			t.Fatal("a lapsed episode opened within the win-back episode's cooldown")
		}
	})
}
