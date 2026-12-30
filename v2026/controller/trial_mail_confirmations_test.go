// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The trial end confirmations (owner 2026-11-30 decision 1): which trials
// owe one, what each says per store and variant, the dunning's first charge,
// every locale.

// The end confirmations: Pro started for a first payment taken in the last
// three days (and within 30 days of the trial's end), the trial ended a day
// to four days after its end with nothing paid, never while a Stripe failure
// is open, only on configured stores.
func TestTrialOutcomesDue(t *testing.T) {
	stores := []string{model.OnboardingStoreApple, model.OnboardingStorePlay, model.OnboardingStoreStripe}
	trial := func(store string, endAgo time.Duration, paidAgo *time.Duration) *model.TrialWindow {
		w := &model.TrialWindow{NetworkId: server.NewId(), Store: store, StartTime: trialMailTestNow.Add(-endAgo - 14*day), EndTime: trialMailTestNow.Add(-endAgo)}
		if paidAgo != nil {
			w.Paid = &model.TrialPaidWindow{PaidAt: trialMailTestNow.Add(-*paidAgo), TransactionId: "in_paid"}
		}
		return w
	}
	ago := func(d time.Duration) *time.Duration { return &d }
	converted := trial(model.OnboardingStoreStripe, 2*day, ago(2*day))
	convertedOld := trial(model.OnboardingStoreApple, 10*day, ago(5*day))
	convertedLate := trial(model.OnboardingStorePlay, 40*day, ago(time.Hour))
	ended := trial(model.OnboardingStoreApple, 2*day, nil)
	endedTooSoon := trial(model.OnboardingStorePlay, 12*time.Hour, nil)
	endedLongAgo := trial(model.OnboardingStorePlay, 6*day, nil)
	failing := trial(model.OnboardingStoreStripe, 2*day, nil)
	open := map[server.Id]bool{failing.NetworkId: true}
	got := map[server.Id]*trialOutcome{}
	for _, outcome := range trialOutcomesDue([]*model.TrialWindow{converted, convertedOld, convertedLate, ended, endedTooSoon, endedLongAgo, failing}, open, stores, trialMailTestNow) {
		got[outcome.Trial.NetworkId] = outcome
	}
	if got[converted.NetworkId] == nil || !got[converted.NetworkId].Converted {
		t.Fatal("a payment two days ago after the trial: no trial_converted")
	}
	if got[ended.NetworkId] == nil || got[ended.NetworkId].Converted {
		t.Fatal("a trial that ended two days ago unpaid: no trial_ended")
	}
	for name, w := range map[string]*model.TrialWindow{"old payment": convertedOld, "payment long after the trial": convertedLate, "ended hours ago": endedTooSoon, "ended six days ago": endedLongAgo, "open Stripe failure": failing} {
		if got[w.NetworkId] != nil {
			t.Fatalf("%s: got %+v", name, got[w.NetworkId])
		}
	}
	if outcomes := trialOutcomesDue([]*model.TrialWindow{ended}, nil, []string{model.OnboardingStoreStripe}, trialMailTestNow); len(outcomes) != 0 {
		t.Fatal("an App Store trial with only Stripe configured")
	}
}

// What trial_converted says was charged: the Stripe invoice's amount, the App
// Store ledger's price (in its currency's minor unit), nothing for Play; a
// failed Stripe read is retried while the payment is young.
func TestTrialConvertedAmount(t *testing.T) {
	ctx := t.Context()
	prev := trialConvertedStripeInvoiceFunc
	defer func() { trialConvertedStripeInvoiceFunc = prev }()
	var readErr error
	trialConvertedStripeInvoiceFunc = func(_ context.Context, invoiceId string) (int64, string, error) {
		if readErr != nil {
			return 0, "", readErr
		}
		return 2999, "usd", nil
	}
	paid := func(store string, paidAgo time.Duration, milliunits *int64, currency string) *model.TrialWindow {
		return &model.TrialWindow{Store: store, Paid: &model.TrialPaidWindow{PaidAt: trialMailTestNow.Add(-paidAgo), TransactionId: "in_paid", PriceMilliunits: milliunits, Currency: currency}}
	}
	if amount, currency, retry := trialConvertedAmount(ctx, paid(model.OnboardingStoreStripe, time.Hour, nil, ""), trialMailTestNow); amount != 2999 || currency != "usd" || retry {
		t.Fatalf("stripe: %d %q %t", amount, currency, retry)
	}
	readErr = errors.New("stripe down")
	if _, _, retry := trialConvertedAmount(ctx, paid(model.OnboardingStoreStripe, time.Hour, nil, ""), trialMailTestNow); !retry {
		t.Fatal("a failed read of a young payment is retried")
	}
	if amount, _, retry := trialConvertedAmount(ctx, paid(model.OnboardingStoreStripe, 3*day, nil, ""), trialMailTestNow); amount != 0 || retry {
		t.Fatal("an old payment goes without the amount")
	}
	if amount, currency, _ := trialConvertedAmount(ctx, paid(model.OnboardingStoreApple, time.Hour, trialMailTestPrice(39_990), "USD"), trialMailTestNow); amount != 3999 || currency != "usd" {
		t.Fatalf("apple usd: %d %q", amount, currency)
	}
	if amount, currency, _ := trialConvertedAmount(ctx, paid(model.OnboardingStoreApple, time.Hour, trialMailTestPrice(6_000_000), "JPY"), trialMailTestNow); amount != 6000 || currency != "jpy" {
		t.Fatalf("apple jpy: %d %q", amount, currency)
	}
	if amount, _, _ := trialConvertedAmount(ctx, paid(model.OnboardingStorePlay, time.Hour, nil, ""), trialMailTestNow); amount != 0 {
		t.Fatal("play's revenue is a placeholder: no amount")
	}
}

// The dunning's first charge: the invoice Stripe made at the trial's end, not
// a renewal a year on, not a subscription without a trial.
func TestStripeTrialFirstChargeEnd(t *testing.T) {
	trialEnd := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	sub := &stripeDunningSubscription{Id: "sub_1", TrialEnd: trialEnd.Unix()}
	for _, test := range []struct {
		name    string
		created time.Time
		sub     *stripeDunningSubscription
		want    bool
	}{
		{"made at the trial's end", trialEnd, sub, true},
		{"made an hour after", trialEnd.Add(time.Hour), sub, true},
		{"a renewal a year on", trialEnd.Add(365 * day), sub, false},
		{"made before the trial ended", trialEnd.Add(-3 * time.Hour), sub, false},
		{"no trial", trialEnd, &stripeDunningSubscription{Id: "sub_2"}, false},
	} {
		got, ok := stripeTrialFirstChargeEnd(&stripeDunningInvoice{Id: "in_1", Created: test.created.Unix()}, test.sub)
		if ok != test.want || (ok && !got.Equal(trialEnd)) {
			t.Fatalf("%s: %s %t", test.name, got, ok)
		}
	}
}

// trial_payment_failed's variants: the trial's end and the amount, the next
// attempt and what keeps Pro; the final notice; the bank's confirmation (no
// crypto line); the button to the invoice or to Manage Subscription; the
// crypto line only where offered.
func TestTrialPaymentFailedTemplateVariants(t *testing.T) {
	trialEnd := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	next := trialEnd.Add(3 * day)
	const hosted = "https://invoice.stripe.com/i/acct_synthetic/live_synthetic"
	base := func(mutate func(*TrialPaymentFailedTemplate)) *TrialPaymentFailedTemplate {
		template := &TrialPaymentFailedTemplate{Lang: "en", TrialEndTime: trialEnd, HostedInvoiceUrl: hosted, AmountDue: 2999, Currency: "usd", NextAttemptTime: &next, Crypto: true}
		mutate(template)
		return template
	}
	for _, test := range []struct {
		name     string
		template *TrialPaymentFailedTemplate
		subject  string
		want     []string
		unwanted []string
	}{
		{"first", base(func(*TrialPaymentFailedTemplate) {}),
			"Your UR Pro trial ended, but the payment didn't go through",
			[]string{"Your free UR Pro trial ended on Dec 1, 2026, and the first payment of $29.99 didn't go through.", "We'll try again automatically on Dec 4, 2026.", "To keep UR Pro, pay the invoice with another card", `href="` + hosted + `"`, ">Pay invoice<", "Or update your payment method", "pay for a year of UR Pro once with crypto", "cancel the card subscription first"},
			nil},
		{"final", base(func(t *TrialPaymentFailedTemplate) { t.Final = true; t.NextAttemptTime = nil }),
			"Final notice: Your payment didn't go through",
			[]string{"This is our last reminder", "$29.99"},
			[]string{"We'll try again"}},
		{"action required", base(func(t *TrialPaymentFailedTemplate) { t.ActionRequired = true }),
			"Confirm your payment to keep UR Pro",
			[]string{"Your bank needs you to confirm the first payment of $29.99", ">Confirm payment<", "where your bank asks you to confirm the payment"},
			[]string{"crypto"}},
		{"action required final", base(func(t *TrialPaymentFailedTemplate) { t.ActionRequired = true; t.Final = true }),
			"Final notice: Confirm your payment",
			[]string{"Your bank still needs you to confirm the first payment of $29.99"},
			nil},
		{"no invoice page, no crypto", base(func(t *TrialPaymentFailedTemplate) { t.HostedInvoiceUrl = ""; t.Crypto = false }),
			"Your UR Pro trial ended, but the payment didn't go through",
			[]string{">Update payment method<", `href="https://ur.io/app/subscription"`, "Sign in at ur.io and open Manage subscription"},
			[]string{"crypto", "invoice.stripe.com"}},
	} {
		subject, html, text, err := RenderEmailTemplate(test.template)
		if err != nil {
			t.Fatalf("%s: %s", test.name, err)
		}
		if subject != test.subject {
			t.Fatalf("%s: subject %q", test.name, subject)
		}
		body := html + "\n" + strings.Join(strings.Fields(text), " ")
		for _, want := range test.want {
			if !strings.Contains(body, want) {
				t.Fatalf("%s: lacks %q", test.name, want)
			}
		}
		for _, unwanted := range test.unwanted {
			if strings.Contains(body, unwanted) {
				t.Fatalf("%s: has %q", test.name, unwanted)
			}
		}
	}
}

// The crypto line goes only where the mail policy lets an offer go under the
// outcomes the network kept: not to a sanctioned country's, nor where none
// are known.
func TestTrialMailCryptoAllowed(t *testing.T) {
	defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()
	if outcomes, _ := model.MailOutcomesForCountry("US"); !trialMailCryptoAllowed(outcomes) {
		t.Fatal("the US may get the crypto line")
	}
	for _, country := range []string{"IR", "KP", ""} {
		if outcomes, _ := model.MailOutcomesForCountry(country); trialMailCryptoAllowed(outcomes) {
			t.Fatalf("%q may not get the crypto line", country)
		}
	}
}

// trial_converted and trial_ended per store: what was charged, where to
// manage or cancel, what happens after a trial that ended.
func TestTrialConfirmationsPerStore(t *testing.T) {
	trialEnd := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name     string
		template Template
		want     []string
		unwanted []string
	}{
		{"stripe converted", &TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStoreStripe, TrialEndTime: trialEnd, Amount: 2999, Currency: "usd"},
			[]string{"Your free UR Pro trial ended on Dec 1, 2026, and your subscription started.", "We charged $29.99 to your card.", "go to ur.io/app/subscription", ">Manage subscription<"}, nil},
		{"apple converted", &TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStoreApple, TrialEndTime: trialEnd, Amount: 3999, Currency: "usd"},
			[]string{"Apple charged $39.99.", "Apple Account settings"}, []string{">Manage subscription<"}},
		{"apple converted, price unknown", &TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStoreApple, TrialEndTime: trialEnd},
			[]string{"Apple charged the price it showed you when you started the trial."}, nil},
		{"play converted", &TrialConvertedTemplate{Lang: "en", Store: model.OnboardingStorePlay, TrialEndTime: trialEnd},
			[]string{"Google Play charged the price it showed you", "Payments &amp; subscriptions"}, []string{">Manage subscription<"}},
		{"ended", &TrialEndedTemplate{Lang: "en", Store: model.OnboardingStorePlay, TrialEndTime: trialEnd, DailyDataGb: "30 GiB"},
			[]string{"Your free UR Pro trial ended on Dec 1, 2026, and you weren't charged.", "30 GiB of data every day", "Hosted proxies you already have keep working.", ">See the plans<"}, nil},
	} {
		subject, html, text, err := RenderEmailTemplate(test.template)
		if err != nil {
			t.Fatalf("%s: %s", test.name, err)
		}
		if subject == "" {
			t.Fatalf("%s: no subject", test.name)
		}
		body := html + "\n" + strings.Join(strings.Fields(text), " ")
		for _, want := range test.want {
			if !strings.Contains(body, want) {
				t.Fatalf("%s: lacks %q", test.name, want)
			}
		}
		for _, unwanted := range test.unwanted {
			if strings.Contains(html, unwanted) {
				t.Fatalf("%s: has %q", test.name, unwanted)
			}
		}
	}
}

// Every trial confirmation renders in every store locale: the layout's lang
// and direction, every placeholder filled, no template action left, no
// English footer or support line in another language, and an SMS line short
// enough for one or two messages.
func TestTrialMailEveryLocaleRenders(t *testing.T) {
	trialEnd := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	next := trialEnd.Add(3 * day)
	placeholder := regexp.MustCompile(`\{[a-z_]+\}`)
	for _, locale := range trialMailLocales {
		templates := []Template{
			&TrialConvertedTemplate{Lang: locale, TimeZone: "Asia/Tokyo", Store: model.OnboardingStoreStripe, TrialEndTime: trialEnd, Amount: 2999, Currency: "usd"},
			&TrialConvertedTemplate{Lang: locale, Store: model.OnboardingStoreApple, TrialEndTime: trialEnd},
			&TrialConvertedTemplate{Lang: locale, Store: model.OnboardingStorePlay, TrialEndTime: trialEnd},
			&TrialEndedTemplate{Lang: locale, Store: model.OnboardingStoreApple, TrialEndTime: trialEnd, DailyDataGb: "30 GiB"},
			&TrialPaymentFailedTemplate{Lang: locale, TrialEndTime: trialEnd, HostedInvoiceUrl: "https://invoice.stripe.com/i/x", AmountDue: 2999, Currency: "usd", NextAttemptTime: &next, Crypto: true},
			&TrialPaymentFailedTemplate{Lang: locale, TrialEndTime: trialEnd, AmountDue: 2999, Currency: "usd", Final: true},
			&TrialPaymentFailedTemplate{Lang: locale, TrialEndTime: trialEnd, HostedInvoiceUrl: "https://invoice.stripe.com/i/x", AmountDue: 2999, Currency: "usd", ActionRequired: true},
			&TrialPaymentFailedTemplate{Lang: locale, TrialEndTime: trialEnd, AmountDue: 2999, Currency: "usd", ActionRequired: true, Final: true},
		}
		for _, template := range templates {
			name := locale + "/" + template.Name()
			subject, html, text, err := RenderEmailTemplate(template)
			if err != nil {
				t.Fatalf("%s: %s", name, err)
			}
			wantDir := "ltr"
			switch locale {
			case "ar", "fa", "he":
				wantDir = "rtl"
			}
			if !strings.Contains(html, `lang="`+locale+`"`) || !strings.Contains(html, `dir="`+wantDir+`"`) {
				t.Fatalf("%s: the layout's lang or dir", name)
			}
			for _, part := range []string{subject, html, text} {
				if strings.Contains(part, "{{") || placeholder.MatchString(part) {
					t.Fatalf("%s: an unfilled placeholder or action in:\n%s", name, part)
				}
			}
			if !strings.Contains(html, "https://ur.io/support") {
				t.Fatalf("%s: the footer's support link", name)
			}
			if locale != "en" {
				for _, english := range []string{"a Network Operator for the UR protocol", "Questions? Contact", "Sent to the address on your URnetwork account"} {
					if strings.Contains(html, english) || strings.Contains(text, english) {
						t.Fatalf("%s: English %q in a localized email", name, english)
					}
				}
			}
			sms, err := RenderSmsTemplate(template)
			if err != nil {
				t.Fatalf("%s: sms: %s", name, err)
			}
			if sms == "" || strings.Contains(sms, "\n") || 320 < len(sms) {
				t.Fatalf("%s: sms %d bytes: %q", name, len(sms), sms)
			}
		}
	}
}

// Every string has every store locale (es-MX and pt read es-419 and pt-BR),
// with the English text's placeholders.
func TestTrialMailStringsComplete(t *testing.T) {
	placeholder := regexp.MustCompile(`\{[a-z_]+\}`)
	for key, translations := range trialMailStrings {
		english := placeholder.FindAllString(translations["en"], -1)
		for _, locale := range trialMailLocales {
			if _, aliased := trialMailLocaleAliases[locale]; aliased {
				continue
			}
			text, ok := translations[locale]
			if !ok || strings.TrimSpace(text) == "" {
				t.Fatalf("%s: no %s text", key, locale)
			}
			got := placeholder.FindAllString(text, -1)
			if strings.Join(sortedStrings(got), ",") != strings.Join(sortedStrings(english), ",") {
				t.Fatalf("%s/%s: placeholders %v, English has %v", key, locale, got, english)
			}
		}
		if len(translations) != len(trialMailLocales)-len(trialMailLocaleAliases) {
			t.Fatalf("%s: %d locales", key, len(translations))
		}
	}
	for alias, target := range trialMailLocaleAliases {
		if trialMailText(alias, "ended.title") != trialMailText(target, "ended.title") {
			t.Fatalf("%s does not read %s", alias, target)
		}
	}
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	for i := 1; i < len(out); i++ {
		for j := i; 0 < j && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
