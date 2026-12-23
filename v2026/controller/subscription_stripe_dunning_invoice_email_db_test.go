package controller

// Database-backed tests of where the failed-payment notices go for an account
// with no email: a seed phrase, wallet or phone account (owner 2026-11-30).
// Before, such an account got no email at all, only the in-app past-due
// notice, while the email its payer typed at Stripe Checkout sat on the
// failing invoice the dunning had already read (customer_email, which Stripe
// copies from the customer when it finalizes the invoice). Now the notices go
// to that address: the first and the final notice of a renewal, and the
// trial's notice of a failed first charge, in the language the network's
// reader gets. The backfill's dry run and the hourly sweep decide the same
// way. An address that is not a valid email sends nothing, as before, and the
// account's own email always wins. With the fake Stripe API of
// subscription_stripe_payment_failed_db_test.go and an injected clock
// (stripeDunningNow). Needs the test database and redis
// (server.DefaultTestEnv).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// Sets the email on the invoice, as Stripe copies it from the customer when
// it finalizes the invoice; "" is Stripe's null. setInvoice replaces the
// invoice, so a test sets the email again after it.
func (self *stripePaymentFailedTestEnv) setInvoiceCustomerEmail(invoiceId string, customerEmail string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	invoice := self.invoices[invoiceId]
	var email any
	if customerEmail != "" {
		email = customerEmail
	}
	invoice["customer_email"] = email
	if customer, ok := invoice["customer"].(map[string]any); ok {
		customer["email"] = email
	}
}

// A network whose admin signs in with a seed phrase alone, shaped as sign-up
// makes one (networkCreateSeedphrase): no email anywhere on the account.
func newStripeDunningSeedphraseTestNetwork(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`,
			userId, name, model.AuthTypeSeedphrase,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)`,
			networkId, name, userId,
		))
	})
	if _, err := model.GenerateSeedphrase(ctx, userId); err != nil {
		t.Fatal(err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		if email := model.GetAccountEmailInTx(ctx, tx, networkId); email != "" {
			t.Fatalf("the seed phrase account has an email: %q", email)
		}
	})
	clientId := server.NewId()
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		ClientId:  &clientId,
		UserId:    userId,
	})
	return networkId, clientSession
}

// A seed phrase account's failing renewal emails the address on its invoice,
// normalized as a sign-in address is: the first notice at the first failure
// and the final one when Stripe's next attempt is its last, each once, while
// the apps show the past-due notice as before. Before, nothing was sent.
func TestStripeDunningEmailsTheInvoiceAddressWhenTheAccountHasNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		networkId, clientSession := newStripeDunningSeedphraseTestNetwork(t, ctx, "dunninginvoiceemail")

		day := 24 * time.Hour
		now := server.NowUtc().Truncate(time.Second)
		setStripeDunningTestClock(t, now)
		created := now.Add(-time.Hour)
		next := created.Add(2 * day)
		// as the payer typed it
		const customerEmail = " Payer-Invoice@Synthetic.Example "
		const email = "payer-invoice@synthetic.example"
		env.setSubscription("sub_synthetic_invoice_email", "cus_synthetic_invoice_email", &networkId, "past_due")
		env.setInvoice("in_synthetic_invoice_email", "sub_synthetic_invoice_email", "cus_synthetic_invoice_email", "open", 1, created, &next, 4000)
		env.setInvoiceCustomerEmail("in_synthetic_invoice_email", customerEmail)

		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_invoice_email")
		message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_invoice_email/first")
		if message == nil || message.UserAuth != email || message.NetworkId == nil || *message.NetworkId != networkId {
			t.Fatalf("the first notice must be owed to the invoice's email %q: %+v", email, message)
		}
		sender := newOutboxTestSender()
		if notices := deliverStripePaymentFailedTestNotices(ctx, sender, email); len(notices) != 1 {
			t.Fatalf("the first failure must email the invoice's address once, got %d notices", len(notices))
		}
		// Stripe delivers at least once
		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_invoice_email")
		if notices := deliverStripePaymentFailedTestNotices(ctx, sender, email); len(notices) != 1 {
			t.Fatalf("a redelivered failure must not email again, got %d notices", len(notices))
		}

		// Stripe's next attempt is its last
		finalNext := created.Add(14 * day)
		env.setInvoice("in_synthetic_invoice_email", "sub_synthetic_invoice_email", "cus_synthetic_invoice_email", "open", 8, created, &finalNext, 4000)
		env.setInvoiceCustomerEmail("in_synthetic_invoice_email", customerEmail)
		setStripeDunningTestClock(t, now.Add(9*day))
		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_invoice_email")
		message = model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_invoice_email/final")
		if message == nil || message.UserAuth != email {
			t.Fatalf("the final notice must be owed to the invoice's email %q: %+v", email, message)
		}
		notices := deliverStripePaymentFailedTestNotices(ctx, sender, email)
		if len(notices) != 2 || stripeDunningSweepTestTemplate(t, notices[0]).Final || !stripeDunningSweepTestTemplate(t, notices[1]).Final {
			t.Fatalf("the invoice's address must get the first then the final notice, got %d notices", len(notices))
		}
		if pastDue := paymentPastDueForNetwork(ctx, networkId, now.Add(9*day), defaultStripeDunningSettings()); pastDue == nil || pastDue.UpdatePaymentUrl != StripeUpdatePaymentMethodUrl {
			t.Fatalf("the apps must still show the past-due notice: %+v", pastDue)
		}
	})
}

// A seed phrase account's failed first charge after a free trial gets the
// trial's notice at the invoice's address, written as for the account's own
// email: in the language and zone of the network's reader (a German reader
// in Germany), with the crypto line where offers may go. Before, nothing was
// sent.
func TestStripeDunningTrialFirstChargeEmailsTheInvoiceAddress(t *testing.T) {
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
		networkId, clientSession := newStripeDunningSeedphraseTestNetwork(t, ctx, "dunningtrialinvoiceemail")
		// a sign-up in Germany: the row keeps its outcomes and tier, the
		// device reported the zone
		germanyOutcomes, germanyTier := model.MailOutcomesForCountry("DE")
		model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
			NetworkId: networkId,
			CreatedAt: now.Add(-20 * 24 * time.Hour),
			Email:     false,
			Locale:    "de-DE",
			Outcomes:  germanyOutcomes,
			PriceTier: germanyTier,
			ExitedAt:  &trialEnd,
		})
		if !model.RecordNetworkMailContext(ctx, networkId, &model.NetworkMailContextReport{TimeZone: "Europe/Berlin"}, now, onboarding.DefaultMailContextSettings()) {
			t.Fatal("the device zone was not recorded")
		}
		env.setSubscription("sub_synthetic_trial_invoice_email", "cus_synthetic_trial_invoice_email", &networkId, "past_due")
		env.stateLock.Lock()
		env.subscriptions["sub_synthetic_trial_invoice_email"]["trial_end"] = trialEnd.Unix()
		env.stateLock.Unlock()
		next := now.Add(2 * 24 * time.Hour)
		env.setInvoice("in_synthetic_trial_invoice_email", "sub_synthetic_trial_invoice_email", "cus_synthetic_trial_invoice_email", "open", 1, trialEnd, &next, 2999)
		const email = "payer-trial@synthetic.example"
		env.setInvoiceCustomerEmail("in_synthetic_trial_invoice_email", email)

		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_trial_invoice_email")
		if message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_trial_invoice_email/first"); message != nil {
			t.Fatalf("a trial's first charge got the renewal notice: %+v", message)
		}
		message := model.GetAccountMessageByKey(ctx, (&TrialPaymentFailedTemplate{}).Name(), "in_synthetic_trial_invoice_email/first")
		if message == nil || message.UserAuth != email {
			t.Fatalf("the trial's notice must be owed to the invoice's email %q: %+v", email, message)
		}
		var notice TrialPaymentFailedTemplate
		if err := json.Unmarshal([]byte(message.TemplateJson), &notice); err != nil {
			t.Fatal(err)
		}
		locale, timeZone, _ := trialMailReader(ctx, networkId)
		if locale != "de" || timeZone != "Europe/Berlin" || notice.Lang != locale || notice.TimeZone != timeZone || !notice.Crypto ||
			!notice.TrialEndTime.Equal(trialEnd) || notice.AmountDue != 2999 || notice.HostedInvoiceUrl == "" {
			t.Fatalf("the trial's notice must be written for the network's reader (%q, %q): %+v", locale, timeZone, notice)
		}

		sender := newOutboxTestSender()
		deliverAccountMessagesAt(ctx, sender, server.NowUtc().Add(time.Minute))
		sent := []outboxTestSend{}
		for _, send := range sender.sent() {
			if send.template.Name() == notice.Name() && send.userAuth == email {
				sent = append(sent, send)
			}
		}
		if len(sent) != 1 {
			t.Fatalf("the trial's notice must be delivered to the invoice's address once, got %d", len(sent))
		}
		if _, bodyHtml, _, err := RenderEmailTemplate(sent[0].template); err != nil || !strings.Contains(bodyHtml, `lang="de"`) {
			t.Fatalf("the trial's notice must render in the reader's language: %v", err)
		}
	})
}

// The backfill's dry run reports the notice of an account with no email whose
// invoice carries one as emailed, and writes nothing. The hourly sweep then
// owes it to that address, and counts only the notice with no address at all
// as unemailed. Before, both reported the two notices alike, as unemailed.
func TestStripeDunningDryRunAndSweepCountTheInvoiceAddress(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		stripeEnv := newStripePaymentFailedTestEnv(t)
		setStripeDunningSweepTestCredentials(t)
		payerNetworkId, _ := newStripeDunningSeedphraseTestNetwork(t, ctx, "dunningsweepinvoiceemail")
		bareNetworkId, _ := newStripeDunningSeedphraseTestNetwork(t, ctx, "dunningsweepnoemail")

		now := server.NowUtc().Truncate(time.Second)
		setStripeDunningTestClock(t, now)
		created := now.Add(-time.Hour)
		next := created.Add(2 * 24 * time.Hour)
		const email = "payer-sweep@synthetic.example"
		stripeEnv.setSubscription("sub_synthetic_sweep_invoice_email", "cus_synthetic_sweep_invoice_email", &payerNetworkId, "past_due")
		stripeEnv.setInvoice("in_synthetic_sweep_invoice_email", "sub_synthetic_sweep_invoice_email", "cus_synthetic_sweep_invoice_email", "open", 1, created, &next, 4000)
		stripeEnv.setInvoiceCustomerEmail("in_synthetic_sweep_invoice_email", email)
		stripeEnv.setLatestInvoice("sub_synthetic_sweep_invoice_email", "in_synthetic_sweep_invoice_email")
		stripeEnv.setSubscription("sub_synthetic_sweep_no_email", "cus_synthetic_sweep_no_email", &bareNetworkId, "past_due")
		stripeEnv.setInvoice("in_synthetic_sweep_no_email", "sub_synthetic_sweep_no_email", "cus_synthetic_sweep_no_email", "open", 1, created, &next, 4000)
		stripeEnv.setLatestInvoice("sub_synthetic_sweep_no_email", "in_synthetic_sweep_no_email")

		rows, err := StripeDunningReport(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		dryRun := map[string]*StripeDunningReportRow{}
		for _, row := range rows {
			dryRun[row.SubscriptionId] = row
		}
		if row := dryRun["sub_synthetic_sweep_invoice_email"]; row == nil || row.NetworkId == nil || *row.NetworkId != payerNetworkId ||
			!row.HasEmail || row.Notice != string(stripePaymentFailedNoticeFirst) {
			t.Fatalf("dry run, an account with no email whose invoice has one: %+v", row)
		}
		if row := dryRun["sub_synthetic_sweep_no_email"]; row == nil || row.NetworkId == nil || *row.NetworkId != bareNetworkId ||
			row.HasEmail || row.Notice != string(stripePaymentFailedNoticeFirst) {
			t.Fatalf("dry run, no email anywhere: %+v", row)
		}
		for _, invoiceId := range []string{"in_synthetic_sweep_invoice_email", "in_synthetic_sweep_no_email"} {
			if failure := model.GetStripeInvoicePaymentFailure(ctx, invoiceId); failure != nil {
				t.Fatalf("the dry run recorded %s: %+v", invoiceId, failure)
			}
		}
		if message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_sweep_invoice_email/first"); message != nil {
			t.Fatalf("the dry run owed a notice: %+v", message)
		}

		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		result := runControllerAuditTask(t, owner, SweepStripeDunning, SweepStripeDunningPost, &SweepStripeDunningArgs{})
		if result.Skip != "" || result.SubscriptionCount != 2 || result.FirstNoticeCount != 2 || result.FinalNoticeCount != 0 ||
			result.NoEmailCount != 1 || result.ErrorCount != 0 {
			t.Fatalf("the sweep must count only the notice with no address as unemailed: %+v", result)
		}
		message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_sweep_invoice_email/first")
		if message == nil || message.UserAuth != email {
			t.Fatalf("the sweep must owe the notice to the invoice's email %q: %+v", email, message)
		}
		if message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_sweep_no_email/first"); message != nil {
			t.Fatalf("a notice with no address was added to the outbox: %+v", message)
		}
		sender := newOutboxTestSender()
		if notices := deliverStripePaymentFailedTestNotices(ctx, sender, email); len(notices) != 1 {
			t.Fatalf("the sweep must email the invoice's address once, got %d", len(notices))
		}
	})
}

// An email on the invoice that is not a valid email address sends nothing, as
// for an account with no email before: no email, and no text to a phone
// number. The failure is still recorded and the apps show the past-due notice.
func TestStripeDunningInvalidInvoiceAddressSendsNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)

		now := server.NowUtc().Truncate(time.Second)
		setStripeDunningTestClock(t, now)
		created := now.Add(-time.Hour)
		next := created.Add(2 * 24 * time.Hour)
		for i, customerEmail := range []string{
			"",
			"   ",
			"not-an-email",
			"payer@",
			"+1 415 555 0100",
			"payer-one@synthetic.example, payer-two@synthetic.example",
		} {
			networkId, clientSession := newStripeDunningSeedphraseTestNetwork(t, ctx, fmt.Sprintf("dunninginvalidemail%d", i))
			subscriptionId := fmt.Sprintf("sub_synthetic_invalid_email_%d", i)
			invoiceId := fmt.Sprintf("in_synthetic_invalid_email_%d", i)
			env.setSubscription(subscriptionId, "cus_"+subscriptionId, &networkId, "past_due")
			env.setInvoice(invoiceId, subscriptionId, "cus_"+subscriptionId, "open", 1, created, &next, 4000)
			env.setInvoiceCustomerEmail(invoiceId, customerEmail)

			deliverStripePaymentFailedTestEvent(t, clientSession, invoiceId)
			if message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, invoiceId+"/first"); message != nil {
				t.Fatalf("invoice email %q: a notice was owed to %q", customerEmail, message.UserAuth)
			}
			failure := model.GetStripeInvoicePaymentFailure(ctx, invoiceId)
			if failure == nil || failure.NetworkId != networkId || failure.FirstNoticeTime == nil {
				t.Fatalf("invoice email %q: the failure must be recorded with its first notice: %+v", customerEmail, failure)
			}
			if pastDue := paymentPastDueForNetwork(ctx, networkId, now, defaultStripeDunningSettings()); pastDue == nil {
				t.Fatalf("invoice email %q: the apps must show the past-due notice", customerEmail)
			}
		}
		sender := newOutboxTestSender()
		deliverAccountMessagesAt(ctx, sender, server.NowUtc().Add(time.Minute))
		for _, send := range sender.sent() {
			if send.template.Name() == stripePaymentFailedTestTemplateName {
				t.Fatalf("an invalid invoice email got a notice sent to %q", send.userAuth)
			}
		}
	})
}

// An account with an email gets its notices there, whatever email the invoice
// carries.
func TestStripeDunningAccountEmailWinsOverTheInvoiceAddress(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		const accountEmail = "dunning-account@synthetic.example"
		const invoiceEmail = "payer-other@synthetic.example"
		networkId, clientSession := newStripePaymentFailedTestNetwork(t, ctx, "dunningaccountemail", accountEmail)

		now := server.NowUtc().Truncate(time.Second)
		setStripeDunningTestClock(t, now)
		created := now.Add(-time.Hour)
		next := created.Add(2 * 24 * time.Hour)
		env.setSubscription("sub_synthetic_account_email", "cus_synthetic_account_email", &networkId, "past_due")
		env.setInvoice("in_synthetic_account_email", "sub_synthetic_account_email", "cus_synthetic_account_email", "open", 1, created, &next, 4000)
		env.setInvoiceCustomerEmail("in_synthetic_account_email", invoiceEmail)

		deliverStripePaymentFailedTestEvent(t, clientSession, "in_synthetic_account_email")
		message := model.GetAccountMessageByKey(ctx, stripePaymentFailedTestTemplateName, "in_synthetic_account_email/first")
		if message == nil || message.UserAuth != accountEmail {
			t.Fatalf("the notice must go to the account's email %q: %+v", accountEmail, message)
		}
		sender := newOutboxTestSender()
		if notices := deliverStripePaymentFailedTestNotices(ctx, sender, accountEmail); len(notices) != 1 {
			t.Fatalf("the account's email must get the notice once, got %d", len(notices))
		}
		if notices := deliverStripePaymentFailedTestNotices(ctx, sender, invoiceEmail); len(notices) != 0 {
			t.Fatalf("the invoice's email got %d notices beside the account's", len(notices))
		}
	})
}
