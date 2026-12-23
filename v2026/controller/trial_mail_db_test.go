// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The trial emails against the database (owner 2026-11-30 decision 1): the
// end confirmations the daily task queues, the reminder's price and its one
// message per network across key formats, and the dunning's notice of a
// failed first charge after a trial. Needs the test database
// (server.DefaultTestEnv).

// The trial messages queued for a network, by template name.
func trialMailTestMessages(t testing.TB, ctx context.Context, networkId server.Id) map[string][]*model.AccountMessage {
	t.Helper()
	messages := map[string][]*model.AccountMessage{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT template_name, template_json FROM account_message_outbox WHERE network_id = $1 ORDER BY create_time`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				message := &model.AccountMessage{}
				server.Raise(result.Scan(&message.TemplateName, &message.TemplateJson))
				messages[message.TemplateName] = append(messages[message.TemplateName], message)
			}
		})
	})
	return messages
}

// A Stripe trial's $0 window (its paid period the free trial) ending at
// trialEnd; with paid, the invoice that took the first year's money.
func insertTrialMailTestStripeTrial(t testing.TB, ctx context.Context, networkId server.Id, trialEnd time.Time, paid bool) {
	t.Helper()
	start := trialEnd.Add(-14 * 24 * time.Hour)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO subscription_renewal (network_id, subscription_type, start_time, end_time, net_revenue_nano_cents, market, transaction_id, paid_end_time, price_tier)
				VALUES ($1, 'supporter', $2, $3, 0, 'stripe', $4, $5, 'standard')
			`,
			networkId, start, trialEnd.Add(30*24*time.Hour), "in_trial_"+networkId.String(), trialEnd,
		))
		if paid {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO subscription_renewal (network_id, subscription_type, start_time, end_time, net_revenue_nano_cents, market, transaction_id, paid_end_time, price_tier)
					VALUES ($1, 'supporter', $2, $3, 28000000000, 'stripe', $4, $5, 'standard')
				`,
				networkId, trialEnd, trialEnd.Add(395*24*time.Hour), "in_paid_"+networkId.String(), trialEnd.Add(365*24*time.Hour),
			))
		}
	})
}

// The daily task's end confirmations and the reminder's price and dedupe.
func TestServiceRemindersTrialConfirmations(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{ServiceReminders: model.ReengagementServiceRemindersConfig{
			TrialEnding:       true,
			TrialEndingStores: []string{model.OnboardingStoreApple, model.OnboardingStorePlay, model.OnboardingStoreStripe},
		}})()
		defer model.Testing_SetProPriceTiers(
			model.Testing_ProPriceTier(model.PriceTierStandard, 4.99, 39.99, "US"),
			model.Testing_ProPriceTier("regional", 0.5, 4),
		)()
		previousInvoice := trialConvertedStripeInvoiceFunc
		trialConvertedStripeInvoiceFunc = func(_ context.Context, invoiceId string) (int64, string, error) {
			return 2999, "usd", nil
		}
		defer func() { trialConvertedStripeInvoiceFunc = previousInvoice }()

		now := server.NowUtc()
		today := dayStart(now)
		newNetwork := func(name string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String(), server.NewId())
			return networkId
		}

		// converted on Stripe a day ago: trial_converted with the invoice's amount
		converted := newNetwork("synthetic-converted")
		insertTrialMailTestStripeTrial(t, ctx, converted, today.Add(-24*time.Hour), true)
		// ended two days ago, nothing paid: trial_ended
		ended := newNetwork("synthetic-ended")
		insertTrialMailTestStripeTrial(t, ctx, ended, today.Add(-2*24*time.Hour), false)
		// ended two days ago with its first charge failing: the dunning's
		// notice owns it, no trial_ended
		failing := newNetwork("synthetic-failing")
		insertTrialMailTestStripeTrial(t, ctx, failing, today.Add(-2*24*time.Hour), false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO stripe_invoice_payment_failure (invoice_id, network_id, customer_id, subscription_id, hosted_invoice_url, attempt_count, first_fail_time, last_fail_time)
					VALUES ($1, $2, 'cus_synthetic', 'sub_synthetic', '', 1, $3, $3)
				`,
				"in_first_"+failing.String(), failing, now,
			))
		})
		// an App Store trial ending in two and a half days: its reminder, with
		// the plan's price at its tier
		reminded := newNetwork("synthetic-reminded")
		insertTrialReachTestStoreTrial(t, ctx, reminded, model.SubscriptionMarketApple, today.Add(2*24*time.Hour+12*time.Hour))
		// a Play trial whose reminder already went under the app event's key:
		// no second message
		alreadyReminded := newNetwork("synthetic-already-reminded")
		insertTrialReachTestStoreTrial(t, ctx, alreadyReminded, model.SubscriptionMarketGoogle, today.Add(2*24*time.Hour+12*time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			addAccountMessageInTx(ctx, tx, &accountMessage{
				key:       "trial_ending/" + alreadyReminded.String() + "/1",
				networkId: &alreadyReminded,
				userAuth:  alreadyReminded.String() + "@bringyour.com",
				template:  &TrialEndingTemplate{EndTime: today.Add(2*24*time.Hour + 12*time.Hour), Store: model.OnboardingStorePlay},
			})
		})

		for range 2 {
			// a second run adds nothing: one message per trial
			if _, err := ServiceReminders(&ServiceRemindersArgs{}, owner); err != nil {
				t.Fatal(err)
			}
		}

		messages := trialMailTestMessages(t, ctx, converted)
		if len(messages["trial_converted"]) != 1 {
			t.Fatalf("converted: %d trial_converted messages", len(messages["trial_converted"]))
		}
		var convertedTemplate TrialConvertedTemplate
		if err := json.Unmarshal([]byte(messages["trial_converted"][0].TemplateJson), &convertedTemplate); err != nil {
			t.Fatal(err)
		}
		if convertedTemplate.Store != model.OnboardingStoreStripe || convertedTemplate.Amount != 2999 || convertedTemplate.Currency != "usd" || !convertedTemplate.TrialEndTime.Equal(today.Add(-24*time.Hour)) {
			t.Fatalf("converted: %+v", convertedTemplate)
		}
		if messages := trialMailTestMessages(t, ctx, ended); len(messages["trial_ended"]) != 1 || len(messages["trial_converted"]) != 0 {
			t.Fatalf("ended: %v", messages)
		}
		if messages := trialMailTestMessages(t, ctx, failing); len(messages["trial_ended"]) != 0 {
			t.Fatal("a trial whose first charge is failing got trial_ended")
		}
		messages = trialMailTestMessages(t, ctx, reminded)
		if len(messages["trial_ending"]) != 1 {
			t.Fatalf("reminded: %d trial_ending messages", len(messages["trial_ending"]))
		}
		var reminder TrialEndingTemplate
		if err := json.Unmarshal([]byte(messages["trial_ending"][0].TemplateJson), &reminder); err != nil {
			t.Fatal(err)
		}
		if reminder.Store != model.OnboardingStoreApple || reminder.Price == nil || reminder.Price.StoreYearlyUsd != 39.99 {
			t.Fatalf("the reminder: %+v %+v", reminder, reminder.Price)
		}
		if _, _, text, err := RenderEmailTemplate(&reminder); err != nil || !strings.Contains(strings.Join(strings.Fields(text), " "), "UR Pro is $39.99 a year in US dollars") {
			t.Fatalf("the reminder's price line: %v\n%s", err, text)
		}
		if messages := trialMailTestMessages(t, ctx, alreadyReminded); len(messages["trial_ending"]) != 1 {
			t.Fatalf("a network reminded under another key got %d reminders", len(messages["trial_ending"]))
		}
	})
}

// A Stripe trial's failed first charge gets the trial's notice, in the
// reader's language and with the crypto line where offers may go; a payment
// after it withdraws the notice unsent. A renewal keeps the renewal notice.
func TestStripeTrialFirstChargeFailureNotice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{ServiceReminders: model.ReengagementServiceRemindersConfig{
			TrialEnding:       true,
			TrialEndingStores: []string{model.OnboardingStoreApple, model.OnboardingStorePlay, model.OnboardingStoreStripe},
		}})()
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()

		now := server.NowUtc().Truncate(time.Second)
		setStripeDunningTestClock(t, now)
		trialEnd := now.Add(-time.Hour)
		// the sign-up row keeps its country's outcomes and tier, never the
		// country
		trial := func(name string, email string, country string, locale string) (server.Id, *session.ClientSession, string) {
			networkId, clientSession := newStripePaymentFailedTestNetwork(t, ctx, name, email)
			outcomes, tier := model.MailOutcomesForCountry(country)
			model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
				NetworkId: networkId,
				CreatedAt: now.Add(-20 * 24 * time.Hour),
				Email:     true,
				Locale:    locale,
				Outcomes:  outcomes,
				PriceTier: tier,
				ExitedAt:  &trialEnd,
			})
			subscriptionId := "sub_trial_" + name
			env.setSubscription(subscriptionId, "cus_trial_"+name, &networkId, "past_due")
			env.stateLock.Lock()
			env.subscriptions[subscriptionId]["trial_end"] = trialEnd.Unix()
			env.stateLock.Unlock()
			invoiceId := "in_trial_" + name
			next := now.Add(2 * 24 * time.Hour)
			env.setInvoice(invoiceId, subscriptionId, "cus_trial_"+name, "open", 1, trialEnd, &next, 2999)
			return networkId, clientSession, invoiceId
		}

		// a German reader in Germany, where offers may go
		const email = "trial-first-charge@synthetic.example"
		_, clientSession, invoiceId := trial("firstcharge", email, "DE", "de-DE")
		deliverStripePaymentFailedTestEvent(t, clientSession, invoiceId)
		if message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, invoiceId+"/first"); message != nil {
			t.Fatalf("a trial's first charge got the renewal notice: %+v", message)
		}
		message := model.GetAccountMessageByKey(ctx, (&TrialPaymentFailedTemplate{}).Name(), invoiceId+"/first")
		if message == nil || message.UserAuth != email {
			t.Fatalf("the trial's notice: %+v", message)
		}
		var notice TrialPaymentFailedTemplate
		if err := json.Unmarshal([]byte(message.TemplateJson), &notice); err != nil {
			t.Fatal(err)
		}
		if notice.Lang != "de" || !notice.Crypto || !notice.TrialEndTime.Equal(trialEnd) || notice.AmountDue != 2999 || notice.HostedInvoiceUrl == "" {
			t.Fatalf("the trial's notice: %+v", notice)
		}
		sender := newOutboxTestSender()
		deliverAccountMessagesAt(ctx, sender, server.NowUtc().Add(time.Minute))
		sent := false
		for _, send := range sender.sent() {
			if send.template.Name() == notice.Name() && send.userAuth == email {
				sent = true
			}
		}
		if !sent {
			t.Fatal("the trial's notice was not delivered")
		}

		// unknown country: no crypto line; paid before delivery: withdrawn
		_, otherSession, otherInvoice := trial("firstchargepaid", "trial-first-charge-paid@synthetic.example", "", "en-US")
		deliverStripePaymentFailedTestEvent(t, otherSession, otherInvoice)
		message = model.GetAccountMessageByKey(ctx, (&TrialPaymentFailedTemplate{}).Name(), otherInvoice+"/first")
		if message == nil {
			t.Fatal("no trial notice for the second trial")
		}
		var otherNotice TrialPaymentFailedTemplate
		if err := json.Unmarshal([]byte(message.TemplateJson), &otherNotice); err != nil || otherNotice.Crypto || otherNotice.Lang != "en" {
			t.Fatalf("an unknown country got the crypto line: %+v %v", otherNotice, err)
		}
		stripeResolveInvoicePaymentFailure(ctx, otherInvoice, model.StripeInvoicePaymentFailureResolvePaid, now)
		message = model.GetAccountMessageByKey(ctx, (&TrialPaymentFailedTemplate{}).Name(), otherInvoice+"/first")
		if message == nil || message.AbandonTime == nil || !strings.HasPrefix(message.LastError, "withdrawn:") {
			t.Fatalf("a paid first charge's notice must be withdrawn: %+v", message)
		}

		// a renewal of a subscription that never had a trial keeps the
		// renewal notice
		renewalNetwork, renewalSession := newStripePaymentFailedTestNetwork(t, ctx, "trialrenewal", "trial-renewal@synthetic.example")
		env.setSubscription("sub_renewal", "cus_renewal", &renewalNetwork, "past_due")
		next := now.Add(2 * 24 * time.Hour)
		env.setInvoice("in_renewal", "sub_renewal", "cus_renewal", "open", 1, now.Add(-time.Hour), &next, 3999)
		deliverStripePaymentFailedTestEvent(t, renewalSession, "in_renewal")
		if model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_renewal/first") == nil {
			t.Fatal("a renewal lost its notice")
		}
		if model.GetAccountMessageByKey(ctx, (&TrialPaymentFailedTemplate{}).Name(), "in_renewal/first") != nil {
			t.Fatal("a renewal got the trial's notice")
		}
	})
}
