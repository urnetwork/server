package controller

import (
	"math/big"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Every template renders through the shared layout with sample data. This pins the
// invariants the deliverability plan relies on (EMAIL1.md §5): a one-line subject,
// no unresolved template actions, only the two wordmark images from the sending
// domain, every link on ur.io (but the footer ask's GitHub and store links), a
// plain-text part without markup, escaped sample values, and an SMS body short
// enough to be one or two messages.
func TestEmailTemplatesRender(t *testing.T) {
	// the one link that legitimately leaves ur.io is the UR protocol site the
	// epoch earnings email points at
	const protocolSite = "https://ur.xyz"
	// and, in the payment-failed notice only, the invoice's Stripe-hosted page,
	// where another card pays it at once (owner request 2026-10-26)
	templateLinkPrefixes := map[string]string{
		(&SubscriptionPaymentFailedTemplate{}).Name(): stripeHostedInvoiceUrlPrefix,
		// and the trial's first charge's notice, its stand-in after a trial
		(&TrialPaymentFailedTemplate{}).Name(): stripeHostedInvoiceUrlPrefix,
	}
	paymentFailedNextAttempt := server.NowUtc().Add(3 * 24 * time.Hour)
	samples := []struct {
		template Template
		// sms is whether the template carries its own short body for phone accounts
		sms bool
	}{
		{&AuthVerifyTemplate{VerifyCode: "482917"}, true},
		{&AuthPasswordResetTemplate{ResetCode: strings.Repeat("ab", 64)}, true},
		{&AuthPasswordSetTemplate{}, true},
		{&NetworkWelcomeTemplate{}, true},
		{&SubscriptionEndedTemplate{}, true},
		{&SubscriptionEndedTemplate{DataOnly: true}, true},
		{&ProviderUpgradeNoticeTemplate{NetworkName: "Synthetic network"}, false},
		{&SecurityRecoveryCodeUsedTemplate{SecurityRecoveryCodeNotice: model.SecurityRecoveryCodeNotice{ActivateTime: server.NowUtc()}}, false},
		{&SecurityRecoveryCodeUsedTemplate{SecurityRecoveryCodeNotice: model.SecurityRecoveryCodeNotice{ActivateTime: server.NowUtc(), NeedsSignature: true}}, false},
		// support's notification of an Embed request, email only
		{&EmbedRequestTemplate{EmbedRequestNotice: model.EmbedRequestNotice{
			NetworkId:            server.NewId(),
			NetworkName:          "synthetic-network",
			AccountUserAuth:      "partner@synthetic.example",
			AppName:              "Synthetic App",
			Website:              "https://app.synthetic.example",
			UseCase:              "Private browsing for the app's users.\nAbout 40,000 installations.",
			ExpectedMonthlyUsers: 40_000,
			ExpectedMonthlyBytes: 2_000_000_000_000,
			RequestTime:          server.NowUtc(),
		}}, false},
		{&EpochEarningsTemplate{
			Epoch:          42,
			Points:         1234.5,
			ShareBps:       71,
			Rank:           17,
			Total:          5210,
			Top200Eligible: true,
			Top200Rank:     143,
			HasWallet:      true,
			UnclaimedRao:   big.NewInt(3_241_000_000),
			EpochEnd:       server.NowUtc(),
		}, true},
		{&EpochEarningsTemplate{
			Epoch:       43,
			Points:      2,
			Top200Bound: true,
			Top200Uid:   17,
			Top200Rank:  9,
			EpochEnd:    server.NowUtc(),
		}, true},
		{&SubscriptionTransferBalanceCodeTemplate{Secret: "K7QX3M2PNB4DLZ8R9YWC5AGHT6", BalanceByteCount: 10 * model.Tib}, false},
		{&SubscriptionDataAppliedTemplate{Secret: "K7QX3M2PNB4DLZ8R9YWC5AGHT6", BalanceByteCount: 1 * model.Tib, NetworkName: "brien"}, false},
		{&X402ReceiptTemplate{
			Description:      "1 TiB data pack & more",
			PriceUsd:         5,
			Asset:            "USDC",
			Network:          "base",
			Transaction:      "0xdeadbeef",
			Pro:              true,
			BalanceByteCount: model.Tib,
		}, false},
		{&SubscriptionPaymentFailedTemplate{
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        4000,
			Currency:         "usd",
			NextAttemptTime:  &paymentFailedNextAttempt,
		}, true},
		{&SubscriptionPaymentFailedTemplate{
			Final:            true,
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        500,
			Currency:         "usd",
		}, true},
		{&SubscriptionPaymentFailedTemplate{AmountDue: 1999, Currency: "eur"}, true},
		// a Team's billing and payout mail, which names the Team (QD-1223)
		{namedTeamBillingMail(&SubscriptionPaymentFailedTemplate{
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        4000,
			Currency:         "usd",
			NextAttemptTime:  &paymentFailedNextAttempt,
		}, "synthetic-team"), true},
		{namedTeamBillingMail(&SubscriptionPaymentFailedTemplate{Final: true, AmountDue: 1999, Currency: "eur"}, "synthetic-team"), true},
		{namedTeamBillingMail(&EpochEarningsTemplate{
			Epoch:          42,
			Points:         1234.5,
			ShareBps:       71,
			Rank:           17,
			Total:          5210,
			Top200Eligible: true,
			Top200Rank:     143,
			HasWallet:      true,
			UnclaimedRao:   big.NewInt(3_241_000_000),
			EpochEnd:       server.NowUtc(),
		}, "synthetic-team"), true},
		{namedTeamBillingMail(&EpochEarningsTemplate{Epoch: 43, Points: 2, EpochEnd: server.NowUtc()}, "synthetic-team"), true},
		// a payment waiting on the customer's bank (3D Secure): the reminders
		// to confirm it
		{&SubscriptionPaymentFailedTemplate{
			ActionRequired:   true,
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        4000,
			Currency:         "usd",
			NextAttemptTime:  &paymentFailedNextAttempt,
		}, true},
		{&SubscriptionPaymentFailedTemplate{
			Final:            true,
			ActionRequired:   true,
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        500,
			Currency:         "usd",
		}, true},
		{&SubscriptionPaymentFailedTemplate{ActionRequired: true, AmountDue: 1999, Currency: "eur"}, true},
		// a Team's payment waiting on the card's bank, which names the Team
		{namedTeamBillingMail(&SubscriptionPaymentFailedTemplate{
			ActionRequired:   true,
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        4000,
			Currency:         "usd",
		}, "synthetic-team"), true},
		{namedTeamBillingMail(&SubscriptionPaymentFailedTemplate{Final: true, ActionRequired: true, AmountDue: 1999, Currency: "eur"}, "synthetic-team"), true},
		// the security notices are email only: no sms body
		{securityWalletNoticeSample(), false},
		{securitySignInNoticeSample(model.SecuritySignInAdded, model.SecuritySignInRemoved), false},
		{securityApiKeyNoticeSample(model.SecurityApiKeyCreated, model.SecurityApiKeyDeleted), false},
		// a start of the indexer enclave that no person asked for, email only
		{indexerRestartedSample(), false},
		// the warning of a hosted proxy that sent to SMTP's port 25, email
		// only
		{hostedProxySmtpWarningSample(), false},
		// the payout wallet disconnect's confirmation code, email only
		{&WalletDisconnectCodeTemplate{Code: "482917", Minutes: 15}, false},
		// the email change's codes, email only: to the current address and to
		// the new one, and the sign-in notices of the request and the change
		{&AuthEmailChangeCodeTemplate{Code: "482917", Minutes: 30, Current: true, OtherEmail: "n…@example.com"}, false},
		{&AuthEmailChangeCodeTemplate{Code: "482917", Minutes: 30, Current: false, OtherEmail: "j…@example.com"}, false},
		{securitySignInNoticeSample(model.SecuritySignInChangeRequested), false},
		{securitySignInNoticeSample(model.SecuritySignInChanged), false},
		{&AuthPasswordSetTemplate{PasswordSetNotice: model.PasswordSetNotice{ChangeTime: &paymentFailedNextAttempt, Via: model.SecurityNoticeViaWeb}}, true},
		// §19.4's downgrade grace warnings (FS-136): a lapse's three leads and a chosen downgrade's two, a Team's
		{&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{Kind: model.NetworkDowngradeGraceKindLapse, LeadDays: 30, HostedByteCount: int64(3 * model.Gib), DeletionTime: server.NowUtc().Add(30 * 24 * time.Hour), FromTier: "pro"}}, false},
		{&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{Kind: model.NetworkDowngradeGraceKindLapse, LeadDays: 7, HostedByteCount: int64(3 * model.Gib), DeletionTime: server.NowUtc().Add(7 * 24 * time.Hour), FromTier: "team"}}, false},
		{&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{Kind: model.NetworkDowngradeGraceKindLapse, LeadDays: 1, HostedByteCount: 1, DeletionTime: server.NowUtc().Add(24 * time.Hour), FromTier: "pro"}}, false},
		{&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{Kind: model.NetworkDowngradeGraceKindChosen, LeadDays: 7, HostedByteCount: int64(512 * model.Mib), DeletionTime: server.NowUtc().Add(7 * 24 * time.Hour), FromTier: "pro"}}, false},
		{&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{Kind: model.NetworkDowngradeGraceKindChosen, LeadDays: 1, HostedByteCount: int64(512 * model.Mib), DeletionTime: server.NowUtc().Add(24 * time.Hour), FromTier: "pro"}}, false},
		// the mails after a plan's end (storage_plan_end.go): the first, one before the day, and a Team's
		{storagePlanEndSample(90, "en", ""), false},
		{storagePlanEndSample(7, "de", ""), false},
		{storagePlanEndSample(1, "en", "acme"), false},
		// §20.9's mails of a Team's seats and plan (team_notice.go)
		{&TeamSeatWaitTemplate{TeamSeatWait: model.TeamSeatWait{NetworkName: "acme", Address: "jo@example.com"}}, false},
		{&TeamSeatWaitTemplate{TeamSeatWait: model.TeamSeatWait{NetworkName: "acme"}}, false},
		{&TeamSeatReadyTemplate{TeamSeatReady: model.TeamSeatReady{NetworkName: "acme"}}, false},
		{&TeamStoreRenewalTemplate{TeamStoreRenewal: model.TeamStoreRenewal{NetworkName: "acme", Market: model.SubscriptionMarketApple, EndTime: server.NowUtc().Add(24 * time.Hour)}}, false},
		{&TeamStoreRenewalTemplate{TeamStoreRenewal: model.TeamStoreRenewal{NetworkName: "acme", Market: model.SubscriptionMarketGoogle, EndTime: server.NowUtc().Add(24 * time.Hour)}}, false},
		{&TeamPlanEndedTemplate{TeamPlanEnded: model.TeamPlanEnded{NetworkName: "acme", EndTime: server.NowUtc(), StorageEndTime: &paymentFailedNextAttempt}}, false},
		{&TeamPlanEndedTemplate{TeamPlanEnded: model.TeamPlanEnded{NetworkName: "acme", EndTime: server.NowUtc(), StorageOnCredits: true}}, false},
		{&TeamPlanEndedTemplate{TeamPlanEnded: model.TeamPlanEnded{NetworkName: "acme", EndTime: server.NowUtc()}}, false},
		// the service reminders (service_reminders_controller.go)
		{&ProEndingTemplate{TermEndTime: server.NowUtc().Add(-16 * 24 * time.Hour), EndTime: server.NowUtc().Add(14 * 24 * time.Hour), Asset: model.SubscriptionMarketMonero}, true},
		{&ProEndingTemplate{TermEndTime: server.NowUtc().Add(-28 * 24 * time.Hour), EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Asset: model.SubscriptionMarketSolana}, true},
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Store: model.OnboardingStoreApple}, true},
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Store: model.OnboardingStorePlay}, true},
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Store: model.OnboardingStoreStripe}, true},
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(3 * 24 * time.Hour), Store: model.OnboardingStoreStripe, SubscriptionId: "sub_sample", Price: &TrialPrice{Amount: 3999, Currency: "usd", Interval: "year"}}, true},
		{&TrialPriceChangedTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Price: "$39.99"}, false},
		// the reminder states the price (owner 2026-11-30 decision 1)
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Store: model.OnboardingStoreStripe, Price: &TrialPrice{Amount: 2999, RegularAmount: 3999, Currency: "usd", Interval: "year"}}, true},
		{&TrialEndingTemplate{EndTime: server.NowUtc().Add(2 * 24 * time.Hour), Store: model.OnboardingStoreApple, Price: &TrialPrice{StoreYearlyUsd: 39.99, StoreFirstYearUsd: 29.99}}, true},
		// the trial end confirmations in English (every locale is in
		// TestTrialMailEveryLocaleRenders)
		{&TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStoreStripe, TrialEndTime: server.NowUtc(), Amount: 2999, Currency: "usd"}, true},
		{&TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStorePlay, TrialEndTime: server.NowUtc()}, true},
		{&TrialEndedTemplate{Lang: "en", Store: model.OnboardingStoreApple, TrialEndTime: server.NowUtc(), DailyDataGb: "30 GiB"}, true},
		{&TrialPaymentFailedTemplate{
			Lang:             "en",
			TrialEndTime:     server.NowUtc(),
			HostedInvoiceUrl: "https://invoice.stripe.com/i/acct_synthetic/live_synthetic?s=ap",
			AmountDue:        2999,
			Currency:         "usd",
			NextAttemptTime:  &paymentFailedNextAttempt,
			Crypto:           true,
		}, true},
		{&TrialPaymentFailedTemplate{Lang: "en", TrialEndTime: server.NowUtc(), AmountDue: 2999, Currency: "usd", ActionRequired: true, Final: true}, true},
		// email only: the task queues it to email logins (every language is
		// in TestGiftEndingTemplateText)
		{&GiftEndingTemplate{EndTime: server.NowUtc().Add(14 * 24 * time.Hour), Lang: "en", TimeZone: "America/Chicago"}, false},
		// a paid gift order's emails, as loaded when sent (gift_delivery.go);
		// every language is in TestGiftEmailTemplatesRenderEveryLanguage
		{func() Template {
			order, codes := giftEmailTestOrder("en", model.GiftDeliveryThem, 3, "Sam", true)
			return giftBuyerTestTemplate(order, codes)
		}(), false},
		{func() Template {
			order, codes := giftEmailTestOrder("en", model.GiftDeliveryMe, 1, "", false)
			return giftBuyerTestTemplate(order, codes)
		}(), false},
		{func() Template {
			order, codes := giftEmailTestOrder("en", model.GiftDeliveryThem, 2, "Sam", true)
			return giftFriendTestTemplate(order, codes, 1)
		}(), false},
	}

	imageSrc := regexp.MustCompile(`src="([^"]+)"`)
	linkHref := regexp.MustCompile(`href="([^"]+)"`)
	allowedImages := map[string]bool{
		"https://ur.io/images/emails/ur-wordmark-black-bg-320.png": true,
		"https://ur.io/images/emails/ur-wordmark-white-320.png":    true,
	}
	allowedLink := func(name string, href string) bool {
		if href == "https://ur.io" || strings.HasPrefix(href, "https://ur.io/") {
			return true
		}
		// the footer's ask to star the builds and rate the app
		if starAndRatingAskTemplateNames[name] && isStarAndRatingAskLink(href) {
			return true
		}
		if href == protocolSite || strings.HasPrefix(href, protocolSite+"/") {
			return true
		}
		return strings.HasPrefix(href, "mailto:") && strings.HasSuffix(href, "@ur.io")
	}

	for _, sample := range samples {
		name := sample.template.Name()
		subject, bodyHtml, bodyText, err := RenderEmailTemplate(sample.template)
		if err != nil {
			t.Fatalf("%s: render: %v", name, err)
		}
		if subject == "" || subject != strings.TrimSpace(subject) || strings.ContainsAny(subject, "\r\n") {
			t.Errorf("%s: subject must be one trimmed line, got %q", name, subject)
		}
		if !strings.HasPrefix(bodyHtml, "<!DOCTYPE html") {
			t.Errorf("%s: html part is not a full document", name)
		}
		// every sample is in English but one of the mails after a plan's end, whose reader is German
		language := "en"
		if planEnd, ok := sample.template.(*StoragePlanEndTemplate); ok {
			language = planEnd.language
		}
		if !strings.Contains(bodyHtml, `<html lang="`+language+`"`) {
			t.Errorf("%s: html part does not say that it is in %q", name, language)
		}
		if strings.Contains(bodyHtml, "{{") || strings.Contains(bodyText, "{{") || strings.Contains(subject, "{{") {
			t.Errorf("%s: unresolved template action", name)
		}
		if len(bodyHtml) > 100*1024 {
			t.Errorf("%s: html part is %d bytes, over Gmail's clipping threshold", name, len(bodyHtml))
		}
		for _, match := range imageSrc.FindAllStringSubmatch(bodyHtml, -1) {
			if !allowedImages[match[1]] {
				t.Errorf("%s: image %q is not one of the hosted wordmarks (update monitor 19.2 if this is deliberate)", name, match[1])
			}
		}
		for _, match := range linkHref.FindAllStringSubmatch(bodyHtml, -1) {
			if prefix, ok := templateLinkPrefixes[name]; ok && strings.HasPrefix(match[1], prefix) {
				continue
			}
			if !allowedLink(name, match[1]) {
				t.Errorf("%s: link %q leaves ur.io", name, match[1])
			}
		}
		if strings.Contains(bodyText, "<") || strings.Contains(bodyText, "&amp;") {
			t.Errorf("%s: text part contains markup or entities", name)
		}
		if !strings.Contains(bodyText, "https://ur.io/support") || !strings.Contains(bodyHtml, "https://ur.io/support") {
			t.Errorf("%s: footer support link missing", name)
		}

		sms, err := RenderSmsTemplate(sample.template)
		if err != nil {
			t.Fatalf("%s: sms: %v", name, err)
		}
		if sample.sms {
			if sms == "" || strings.Contains(sms, "\n") || len(sms) > 320 {
				t.Errorf("%s: sms body must be one short line, got %d bytes: %q", name, len(sms), sms)
			}
		} else if sms != bodyText {
			t.Errorf("%s: template without an sms body must fall back to the text part", name)
		}
	}
}

func TestProviderUpgradeNoticeTemplateDraft(t *testing.T) {
	subject, bodyHtml, bodyText, err := RenderEmailTemplate(&ProviderUpgradeNoticeTemplate{
		NetworkName: "Synthetic & <script>network</script>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if subject != "Action needed: update your URnetwork provider" {
		t.Fatalf("provider notice subject = %q", subject)
	}
	for _, want := range []string{"Synthetic &amp; &lt;script&gt;network&lt;/script&gt;", "https://ur.io/install", "support@ur.io", "failing current connection checks"} {
		if !strings.Contains(bodyHtml, want) {
			t.Errorf("provider notice HTML missing %q", want)
		}
	}
	if strings.Contains(bodyHtml, "<script>network</script>") {
		t.Fatal("network name was not HTML-escaped")
	}
	normalText := strings.Join(strings.Fields(bodyText), " ")
	for _, want := range []string{"Synthetic & <script>network</script>", "https://ur.io/install", "support@ur.io", "failing current connection checks"} {
		if !strings.Contains(normalText, want) {
			t.Errorf("provider notice text missing %q", want)
		}
	}
	for _, unsupported := range []string{"verified binary", "will be quarantined", "deadline"} {
		if strings.Contains(strings.ToLower(bodyText), unsupported) {
			t.Errorf("provider notice overstates unproved action %q", unsupported)
		}
	}
}

func TestEmailTemplatesEscapeSampleValues(t *testing.T) {
	_, bodyHtml, bodyText, err := RenderEmailTemplate(&X402ReceiptTemplate{
		Description: `1 TiB data pack & <b>more</b>`,
		PriceUsd:    5,
		Asset:       "USDC",
		Network:     "base",
		Transaction: "0xdeadbeef",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(bodyHtml, "<b>more</b>") || !strings.Contains(bodyHtml, "&amp; &lt;b&gt;more&lt;/b&gt;") {
		t.Errorf("html part did not escape the description: %s", bodyHtml)
	}
	if !strings.Contains(bodyText, "1 TiB data pack & <b>more</b>") {
		t.Errorf("text part altered the description")
	}
}

func TestEmailTemplatesDeepLinks(t *testing.T) {
	// with a wallet and a leaf: the claim route; eligible: the top200 route
	_, bodyHtml, bodyText, err := RenderEmailTemplate(&EpochEarningsTemplate{
		Epoch: 42, Points: 12.5, ShareBps: 71, Rank: 3, Total: 100,
		Top200Eligible: true, Top200Rank: 5, HasWallet: true,
		UnclaimedRao: big.NewInt(3_241_000_000), EpochEnd: server.NowUtc(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"https://ur.io/app/account/claim",
		"https://ur.io/app/account/top200",
		"3.2410 SN25α",
		"#3 of 100",
		"0.71%",
		"Top 200 · you qualify",
	} {
		if !strings.Contains(bodyHtml, want) || !strings.Contains(bodyText, want) {
			t.Errorf("epoch earnings email missing %q", want)
		}
	}
	// no wallet: the connect prompt links the claim route, no claim button
	_, bodyHtml, bodyText, err = RenderEmailTemplate(&EpochEarningsTemplate{
		Epoch: 42, Points: 12.5, Rank: 3, Total: 100, EpochEnd: server.NowUtc(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodyText, "Connect a Bittensor wallet") || strings.Contains(bodyText, "Claim your SN25α") {
		t.Errorf("no-wallet epoch earnings email should prompt for a wallet, not a claim")
	}
	if strings.Contains(bodyHtml, "Top 200") {
		t.Errorf("a network outside the cutoff must not get the Top 200 badge")
	}
	// bound: the uid line, no claim-your-spot button
	_, bodyHtml, _, err = RenderEmailTemplate(&EpochEarningsTemplate{
		Epoch: 42, Points: 1, Top200Bound: true, Top200Uid: 17, Top200Rank: 9, EpochEnd: server.NowUtc(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodyHtml, "Top 200 · UID 17 · rank #9") || strings.Contains(bodyHtml, "Claim your head spot") {
		t.Errorf("bound network should show its uid line only")
	}

	_, bodyHtml, bodyText, err = RenderEmailTemplate(&SubscriptionTransferBalanceCodeTemplate{
		Secret: "K7QX3M2PNB4DLZ8R9YWC5AGHT6", BalanceByteCount: model.Tib,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the code rides in the fragment, which never reaches a server log; the
	// Balance codes screen prefills from it
	codeLink := "https://ur.io/app/balance-codes#code=K7QX3M2PNB4DLZ8R9YWC5AGHT6"
	if !strings.Contains(bodyHtml, `href="`+codeLink+`"`) || !strings.Contains(bodyText, codeLink) {
		t.Errorf("balance code deep link missing: want %s", codeLink)
	}
}

// isStarAndRatingAskLink is whether href is one of the footer ask's links
// (starAndRatingAskLinks): the builds' repository and the store listings.
func isStarAndRatingAskLink(href string) bool {
	return slices.Contains(starAndRatingAskLinks, href)
}

// The payment and product emails ask readers to star the product builds and
// rate the app, in their footer, in both parts and in English only; the
// sign-in, security and code emails and the failed-payment and ending emails
// never do.
func TestStarAndRatingAskFooter(t *testing.T) {
	paymentFailedNextAttempt := server.NowUtc().Add(3 * 24 * time.Hour)
	asks := []Template{
		&NetworkWelcomeTemplate{},
		&ProviderUpgradeNoticeTemplate{NetworkName: "Synthetic network"},
		&EpochEarningsTemplate{Epoch: 42, Points: 12.5, Rank: 3, Total: 100, EpochEnd: server.NowUtc()},
		&SubscriptionTransferBalanceCodeTemplate{Secret: "K7QX3M2PNB4DLZ8R9YWC5AGHT6", BalanceByteCount: 10 * model.Tib},
		&SubscriptionDataAppliedTemplate{Secret: "K7QX3M2PNB4DLZ8R9YWC5AGHT6", BalanceByteCount: 1 * model.Tib, NetworkName: "synthetic"},
		&X402ReceiptTemplate{Description: "1 TiB data pack", PriceUsd: 5, Asset: "USDC", Network: "base", Transaction: "0xdeadbeef", BalanceByteCount: model.Tib},
		&TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStoreStripe, TrialEndTime: server.NowUtc(), Amount: 2999, Currency: "usd"},
		func() Template {
			order, codes := giftEmailTestOrder("en", model.GiftDeliveryMe, 1, "", false)
			return giftBuyerTestTemplate(order, codes)
		}(),
	}
	never := []Template{
		&AuthVerifyTemplate{VerifyCode: "482917"},
		&AuthPasswordResetTemplate{ResetCode: strings.Repeat("ab", 64)},
		&WalletDisconnectCodeTemplate{Code: "482917", Minutes: 15},
		securityWalletNoticeSample(),
		&SubscriptionEndedTemplate{},
		&SubscriptionPaymentFailedTemplate{AmountDue: 1999, Currency: "eur"},
		&TrialPaymentFailedTemplate{Lang: "en", TrialEndTime: server.NowUtc(), AmountDue: 2999, Currency: "usd", NextAttemptTime: &paymentFailedNextAttempt},
		&ProEndingTemplate{TermEndTime: server.NowUtc().Add(-16 * 24 * time.Hour), EndTime: server.NowUtc().Add(14 * 24 * time.Hour), Asset: model.SubscriptionMarketMonero},
		// localized: no English line in another language
		&TrialConvertedTemplate{Lang: "de", Store: model.OnboardingStoreStripe, TrialEndTime: server.NowUtc(), Amount: 2999, Currency: "eur"},
		func() Template {
			order, codes := giftEmailTestOrder("es", model.GiftDeliveryMe, 1, "", false)
			return giftBuyerTestTemplate(order, codes)
		}(),
	}
	for _, template := range asks {
		_, bodyHtml, bodyText, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatalf("%s: %v", template.Name(), err)
		}
		for _, link := range starAndRatingAskLinks {
			if !strings.Contains(bodyHtml, `href="`+link+`"`) || !strings.Contains(bodyText, link) {
				t.Errorf("%s: footer ask lacks %s", template.Name(), link)
			}
		}
		if !strings.Contains(bodyText, "star our builds on GitHub and rate the app") {
			t.Errorf("%s: text part lacks the ask", template.Name())
		}
		// in the footer: after the body's reason line, before the copyright
		if ask, copyright := strings.Index(bodyText, "If URnetwork works for you"), strings.Index(bodyText, "© "); ask < 0 || copyright < ask {
			t.Errorf("%s: the ask must sit in the footer above the copyright", template.Name())
		}
	}
	for _, template := range never {
		_, bodyHtml, bodyText, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatalf("%s: %v", template.Name(), err)
		}
		if strings.Contains(bodyHtml, "github.com/urnetwork") || strings.Contains(bodyText, "github.com/urnetwork") || strings.Contains(bodyText, "If URnetwork works for you") {
			t.Errorf("%s: must not carry the footer ask", template.Name())
		}
	}
}

// A lapse's warning blames the payment only where the market said that it failed (§20.7's grace_reason).
func TestStorageGraceWarningNamesAFailedPaymentOnlyWhenKnown(t *testing.T) {
	for _, paymentFailed := range []bool{false, true} {
		_, html, text, err := RenderEmailTemplate(&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{
			Kind: model.NetworkDowngradeGraceKindLapse, LeadDays: 7, HostedByteCount: 128,
			DeletionTime: time.Date(2027, 2, 3, 0, 0, 0, 0, time.UTC), FromTier: "pro", PaymentFailed: paymentFailed,
		}})
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{html, text} {
			if strings.Contains(body, "Your Pro plan ended because the payment didn't go through") != paymentFailed || strings.Contains(body, "payment") != paymentFailed {
				t.Errorf("a lapse whose payment failed is known %t says:\n%s", paymentFailed, body)
			}
		}
	}
}

// A warning that went out late names the days left and their day, never its lead beside another day.
func TestStorageGraceWarningSentLateNamesTheDaysLeft(t *testing.T) {
	for _, c := range []struct {
		leadDays int
		daysLeft int
		want     string
	}{
		{leadDays: 7, daysLeft: 0, want: "in 7 days"},
		{leadDays: 7, daysLeft: 4, want: "in 4 days"},
		{leadDays: 7, daysLeft: 1, want: "tomorrow"},
		{leadDays: 1, daysLeft: 0, want: "tomorrow"},
	} {
		subject, html, text, err := RenderEmailTemplate(&StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{
			Kind: model.NetworkDowngradeGraceKindLapse, LeadDays: c.leadDays, DaysLeft: c.daysLeft, HostedByteCount: 128,
			DeletionTime: time.Date(2027, 2, 3, 0, 0, 0, 0, time.UTC), FromTier: "pro",
		}})
		if err != nil {
			t.Fatal(err)
		}
		want := "The rest of your old storage is deleted " + c.want
		if strings.TrimSpace(subject) != want || !strings.Contains(html, want) || !strings.Contains(text, want) || !strings.Contains(text, "February 3, 2027") {
			t.Errorf("a %d-day warning with %d days left says %q:\n%s", c.leadDays, c.daysLeft, subject, text)
		}
	}
}

// A grace stands only for a network that brought its storage home, so its warning never says that the files themselves or
// a subscription end, whatever its kind, nor how much is left here.
func TestStorageGraceWarningSaysThatTheRestGoes(t *testing.T) {
	for _, kind := range []string{model.NetworkDowngradeGraceKindLapse, model.NetworkDowngradeGraceKindChosen, model.NetworkDowngradeGraceKindChange} {
		warning := &StorageGraceWarningTemplate{StorageGraceWarning: model.StorageGraceWarning{
			Kind: kind, LeadDays: 7, HostedByteCount: 128,
			DeletionTime: time.Date(2027, 2, 3, 0, 0, 0, 0, time.UTC), FromTier: "pro",
		}}
		subject, html, text, err := RenderEmailTemplate(warning)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, strings.TrimSpace(subject), "The rest of your old storage is deleted in 7 days")
		for _, body := range []string{html, text} {
			for _, phrase := range []string{"You brought your storage home", "what is left of your old storage", "February 3, 2027"} {
				if !strings.Contains(body, phrase) {
					t.Errorf("%s: missing %q in the warning", kind, phrase)
				}
			}
			for _, phrase := range []string{"plan ended", "canceled", "migration wizard", "Renew", "128"} {
				if strings.Contains(body, phrase) {
					t.Errorf("%s: the warning says %q", kind, phrase)
				}
			}
		}
	}
}
