package model

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect"
)

// TestValidateClientEvent pins the closed schema: exact names, exact prop keys,
// typed values, required props, and the server-only names refused from clients.
func TestValidateClientEvent(t *testing.T) {
	// happy paths
	props, err := ValidateClientEvent(EventOnboardingStepShown, map[string]any{
		"step": "plan", "index": float64(2), "elapsed_ms": float64(1500),
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, "plan", props["step"])
	connect.AssertEqual(t, int64(2), props["index"])
	connect.AssertEqual(t, int64(1500), props["elapsed_ms"])

	props, err = ValidateClientEvent(EventOfferScreenShown, map[string]any{
		"surface": "intro_step", "experiment": "offer_screen", "variant": "control",
		"tier": "regional", "price_shown": 3.0, "currency": "USD", "expires_in_s": float64(432000),
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, 3.0, props["price_shown"])

	_, err = ValidateClientEvent(EventOfferCtaTapped, map[string]any{"plan": "yearly", "store": "play"})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateClientEvent(EventOfferDeclined, map[string]any{"control": "free_plan_link", "elapsed_ms": float64(10)})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateClientEvent(EventPurchaseFailed, map[string]any{
		"store": "stripe", "product": "pro_yearly", "plan": "yearly", "trial": true,
		"price": 29.99, "currency": "USD", "error_class": "card_declined",
	})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateClientEvent(EventConnectFirst, nil)
	connect.AssertEqual(t, nil, err)
	_, err = ValidateClientEvent(EventWidgetAdded, map[string]any{"kind": "globe"})
	connect.AssertEqual(t, nil, err)
	props, err = ValidateClientEvent(EventFeedbackSubmitted, map[string]any{
		"rating": float64(4), "reason": "too_slow", "has_text": true, "text": "  works   well ",
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, "works   well", props["text"])
	// the landing page's feedback widget names itself; nothing else does
	props, err = ValidateClientEvent(EventFeedbackSubmitted, map[string]any{
		"rating": float64(5), "has_text": true, "text": "more exits", "source": EventFeedbackSourceLandingWidget,
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, "landing_widget", props["source"])
	_, err = ValidateClientEvent(EventFeedbackSubmitted, map[string]any{"rating": float64(5), "source": "popup"})
	connect.AssertEqual(t, true, err != nil)
	_, err = ValidateClientEvent(EventFeedbackSubmitted, map[string]any{"rating": float64(5), "source": float64(1)})
	connect.AssertEqual(t, true, err != nil)
	_, err = ValidateClientEvent(EventSignupOptoutChanged, map[string]any{"product_updates": false})
	connect.AssertEqual(t, nil, err)

	// nil prop values are dropped, not rejected
	props, err = ValidateClientEvent(EventOnboardingStepSkipped, map[string]any{"step": "widgets", "index": nil})
	connect.AssertEqual(t, nil, err)
	_, hasIndex := props["index"]
	connect.AssertEqual(t, false, hasIndex)

	// refusals
	refused := func(name string, props map[string]any, fragment string) {
		_, err := ValidateClientEvent(name, props)
		if err == nil {
			t.Errorf("%s %v: expected a refusal", name, props)
			return
		}
		if _, ok := err.(*EventValidationError); !ok {
			t.Errorf("%s: expected an EventValidationError, got %T", name, err)
		}
		if !strings.Contains(err.Error(), fragment) {
			t.Errorf("%s: expected %q in %q", name, fragment, err.Error())
		}
	}
	refused("offer.shown", nil, "unknown event name")
	refused(EventLandingClicked, map[string]any{"step": "e1"}, "written by the server")
	refused(EventEmailSent, map[string]any{"step": "e1"}, "written by the server")
	refused(EventRetentionD7, nil, "written by the server")
	refused(EventOnboardingStepShown, map[string]any{"step": "plan", "user_email": "a@b.c"}, "unknown prop")
	refused(EventOnboardingStepShown, map[string]any{"index": float64(1)}, "missing prop \"step\"")
	refused(EventOnboardingStepShown, map[string]any{"step": "has space"}, "token")
	refused(EventOnboardingStepShown, map[string]any{"step": strings.Repeat("x", 65)}, "token")
	refused(EventOnboardingStepShown, map[string]any{"step": "plan", "index": 1.5}, "integer")
	refused(EventOnboardingStepShown, map[string]any{"step": "plan", "index": float64(-1)}, "in [0, 1000]")
	refused(EventOfferScreenShown, map[string]any{"surface": "popup"}, "one of")
	refused(EventOfferScreenShown, map[string]any{"surface": "intro_step", "currency": "DOLLARS"}, "token of at most 3")
	refused(EventOfferCtaTapped, map[string]any{"plan": "yearly", "store": "paypal"}, "one of")
	refused(EventPurchaseStarted, map[string]any{"store": "apple", "trial": "yes"}, "boolean")
	refused(EventPurchaseStarted, map[string]any{"store": "apple", "price": "free"}, "number")
	refused(EventFeedbackSubmitted, map[string]any{"rating": float64(6)}, "in [1, 5]")
	refused(EventFeedbackSubmitted, map[string]any{"text": strings.Repeat("a", 2001)}, "at most 2000")
	refused(EventFeedbackSubmitted, map[string]any{"text": "\xff\xfe"}, "utf-8")
	refused(EventSignupOptoutChanged, map[string]any{}, "missing prop")
	refused(EventConnectFirst, map[string]any{"anything": 1}, "unknown prop")
}

func TestEventSchemaLists(t *testing.T) {
	clientNames := ClientEventNames()
	// 15 onboarding events, the apps' 10 in-app re-engagement events, the
	// welcome offer decision (offer.screen.eligible), the paywall impression
	// (paywall.shown), the 3 product-updates prompt events, and the 2 data
	// and plan alerts and 2 out-of-data upsell events
	connect.AssertEqual(t, 34, len(clientNames))
	for _, name := range clientNames {
		spec := EventSpecFor(name)
		connect.AssertEqual(t, false, spec.ServerOnly)
		connect.AssertEqual(t, EventOwnerClient, spec.Owner)
	}
	serverNames := ServerEventNames()
	// 15 onboarding events, feedback.tapped, the 12 reengage.* events, the
	// two sign-up cohort events, the offer email exposure, the
	// never-connected offer test's exposure, the browser extension's offer
	// (offer.extension.exposed), the applied unsubscribe
	// (product_updates.unsubscribe_applied) and the outbound stream's two
	// answer events (an answer saved, a call asked)
	connect.AssertEqual(t, 36, len(serverNames))
	for _, name := range serverNames {
		spec := EventSpecFor(name)
		connect.AssertEqual(t, true, spec.ServerOnly)
		connect.AssertEqual(t, true, spec.Owner != EventOwnerClient)
	}
	connect.AssertEqual(t, true, EventSpecFor("nope") == nil)
	// a tap on an email's feedback link and the re-engagement record are the
	// server's to write: no client may forge them
	for _, name := range []string{EventFeedbackTapped, EventReengageEpisodeStarted, EventReengageEmailSent, EventReengageReason, EventReengageKeep, EventReengageExit} {
		connect.AssertEqual(t, true, EventSpecFor(name) != nil && EventSpecFor(name).ServerOnly)
		_, err := ValidateClientEvent(name, map[string]any{})
		connect.AssertEqual(t, true, err != nil)
	}
	// connect.day is the server's connection history: never from a client
	connect.AssertEqual(t, true, EventSpecFor(EventConnectDay).ServerOnly)
	_, err := ValidateClientEvent(EventConnectDay, map[string]any{})
	connect.AssertEqual(t, true, err != nil)
	connect.AssertEqual(t, []string{"text"}, EventTextPropKeys(EventFeedbackSubmitted))
	connect.AssertEqual(t, 0, len(EventTextPropKeys(EventConnectFirst)))

	// the server may write any name, client names included
	_, err = ValidateServerEvent(EventSignupOptoutChanged, map[string]any{"product_updates": true})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateServerEvent(EventAppOpened, map[string]any{"step": "e1_connect", "flow_step": "e1"})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateServerEvent(EventEmailOpened, map[string]any{"step": "e3_last_chance", "flow_step": "e5"})
	connect.AssertEqual(t, nil, err)
	_, err = ValidateServerEvent(EventEmailOpened, map[string]any{"step": "e3_last_chance", "flow_step": "e6"})
	connect.AssertEqual(t, true, err != nil)
	_, err = ValidateServerEvent(EventAppOpened, map[string]any{"token": "x"})
	connect.AssertEqual(t, true, err != nil)
}

func TestIsEventToken(t *testing.T) {
	connect.AssertEqual(t, true, IsEventToken("pro_yearly.v2:a+b-c", 64))
	connect.AssertEqual(t, false, IsEventToken("", 64))
	connect.AssertEqual(t, false, IsEventToken("a b", 64))
	connect.AssertEqual(t, false, IsEventToken("é", 64))
	connect.AssertEqual(t, false, IsEventToken("abc", 2))
}

// Every store the sdk names for a purchase is one the schema takes (sdk
// client_events.go: a crypto purchase names its coin's market). Before the
// TAO, Bitcoin and ETH coins, purchase and offer events naming bittensor,
// bitcoin or ethereum were refused one at a time, and the rest of each batch
// was kept. Every one-time crypto market and solana (USDC and native SOL)
// must stay an event store.
func TestEventStoresTakeEveryCryptoCoinsMarket(t *testing.T) {
	stores := []string{"apple", "play", "stripe", "solana", "zcash", "monero", "bittensor", "bitcoin", "ethereum"}
	stores = append(stores, SubscriptionMarketSolana)
	stores = append(stores, SubscriptionOneTimeCryptoMarkets...)
	for _, store := range stores {
		for _, name := range []string{EventPurchaseStarted, EventPurchaseCompleted} {
			_, err := ValidateClientEvent(name, map[string]any{"store": store})
			connect.AssertEqual(t, err, nil)
		}
		_, err := ValidateClientEvent(EventOfferCtaTapped, map[string]any{"plan": "yearly", "store": store})
		connect.AssertEqual(t, err, nil)
		for _, name := range []string{EventTrialConverted, EventTrialCancelled, EventRefund} {
			_, err := ValidateServerEvent(name, map[string]any{"store": store})
			connect.AssertEqual(t, err, nil)
		}
	}
	// a store no app sends is still refused
	_, err := ValidateClientEvent(EventPurchaseStarted, map[string]any{"store": "litecoin"})
	connect.AssertEqual(t, err != nil, true)
}

// The apps' in-app re-engagement events (the sdk's ReengageInApp): exactly
// the props the sdk's constructors make, typed, with the closed answer and
// auto-connect vocabularies.
func TestValidateReengageInAppEvents(t *testing.T) {
	props, err := ValidateClientEvent(EventReengageReminderScheduled, map[string]any{
		"experiment": "reengage_reminder_1", "variant": "holdout", "day": float64(14),
		"fire_in_s": float64(14 * 24 * 60 * 60), "permission": true, "enabled": true,
		"highlight": "connection_fixes",
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, int64(14), props["day"])
	connect.AssertEqual(t, int64(1209600), props["fire_in_s"])
	// before any plan response the device has no arm, and the neutral line
	// names nothing
	_, err = ValidateClientEvent(EventReengageReminderScheduled, map[string]any{
		"day": float64(30), "fire_in_s": float64(0), "permission": false, "enabled": false,
	})
	connect.AssertEqual(t, nil, err)

	accepted := []struct {
		name  string
		props map[string]any
	}{
		{EventReengageReminderOpened, map[string]any{"day": float64(30)}},
		{EventReengageReminderOpened, map[string]any{"day": float64(14), "highlight": "post_quantum"}},
		{EventReengageReminderSettingChanged, map[string]any{"enabled": false}},
		{EventReengageWelcomeBackShown, map[string]any{"quiet_days": float64(31), "highlights": float64(2)}},
		{EventReengageWelcomeBackConnect, map[string]any{"quiet_days": float64(31)}},
		{EventReengageWelcomeBackDismissed, map[string]any{"quiet_days": float64(400)}},
		{EventReengageAutoConnectShown, map[string]any{"kind": "on_demand"}},
		{EventReengageAutoConnectAccepted, map[string]any{"kind": "always_on"}},
		{EventReengageAutoConnectDismissed, map[string]any{"kind": "launch_at_startup"}},
		{EventProductUpdatesPromptShown, map[string]any{"connected_days": float64(7)}},
		{EventProductUpdatesPromptOpened, map[string]any{"connected_days": float64(7)}},
		{EventProductUpdatesPromptDismissed, map[string]any{"connected_days": float64(9)}},
	}
	for _, reason := range ReengagementReasonValues {
		accepted = append(accepted, struct {
			name  string
			props map[string]any
		}{EventReengageReasonSubmitted, map[string]any{"reason": reason, "surface": "welcome_back"}})
	}
	for _, c := range accepted {
		if _, err := ValidateClientEvent(c.name, c.props); err != nil {
			t.Errorf("%s %v: %s", c.name, c.props, err)
		}
	}

	refused := []struct {
		name  string
		props map[string]any
	}{
		{EventReengageReminderScheduled, map[string]any{"fire_in_s": float64(10)}},
		{EventReengageReminderScheduled, map[string]any{"day": float64(14), "fire_in_s": float64(-1)}},
		{EventReengageReminderScheduled, map[string]any{"day": float64(14), "fire_in_s": float64(1), "network": "x"}},
		{EventReengageReminderSettingChanged, map[string]any{}},
		{EventReengageReasonSubmitted, map[string]any{"reason": "too_slow"}},
		{EventReengageReasonSubmitted, map[string]any{"reason": "slow", "surface": "email"}},
		{EventReengageAutoConnectShown, map[string]any{"kind": "kill_switch"}},
		{EventReengageWelcomeBackShown, map[string]any{"text": "free text"}},
	}
	for _, c := range refused {
		if _, err := ValidateClientEvent(c.name, c.props); err == nil {
			t.Errorf("%s %v: accepted", c.name, c.props)
		}
	}
	// the server's own record of an answer stays the server's to write
	_, err = ValidateClientEvent(EventReengageReason, map[string]any{"reason": "slow", "flow_step": "r2"})
	connect.AssertEqual(t, true, err != nil)
}

// The apps' out-of-data upsell and data and plan alerts (owner 2026-12-15):
// the alerts carry nothing, the upsell names the plan and what it offers, and
// a welcome offer shown on the out-of-data screen names that surface.
func TestValidateOutOfDataUpsellEvents(t *testing.T) {
	for _, name := range []string{EventAlertDataLowShown, EventAlertProEndingShown} {
		_, err := ValidateClientEvent(name, map[string]any{})
		connect.AssertEqual(t, nil, err)
		_, err = ValidateClientEvent(name, map[string]any{"plan": "free"})
		connect.AssertEqual(t, true, err != nil)
	}
	for _, name := range []string{EventUpsellOutOfDataShown, EventUpsellOutOfDataTapped} {
		for _, plan := range EventUpsellPlans {
			for _, offer := range EventUpsellOffers {
				props, err := ValidateClientEvent(name, map[string]any{"plan": plan, "offer": offer})
				connect.AssertEqual(t, nil, err)
				connect.AssertEqual(t, plan, props["plan"])
				connect.AssertEqual(t, offer, props["offer"])
			}
		}
		for _, props := range []map[string]any{
			{},
			{"plan": "free"},
			{"offer": "trial"},
			{"plan": "basic", "offer": "trial"},
			{"plan": "free", "offer": "coupon"},
			{"plan": "pro", "offer": "data", "price": float64(5)},
		} {
			_, err := ValidateClientEvent(name, props)
			connect.AssertEqual(t, true, err != nil)
		}
	}
	for _, surface := range []string{OnboardingOfferSurfaceOutOfData, OnboardingOfferSurfaceExtension} {
		_, err := ValidateClientEvent(EventOfferScreenShown, map[string]any{"surface": surface})
		connect.AssertEqual(t, nil, err)
	}
	// the stored names fit network_onboarding_event.name varchar(64)
	for _, name := range []string{EventAlertDataLowShown, EventAlertProEndingShown, EventUpsellOutOfDataShown, EventUpsellOutOfDataTapped} {
		connect.AssertEqual(t, true, len(name) <= 64)
	}
}

// The extension's welcome offer step is recorded by the server alone, with whether
// an offer was shown.
func TestOfferExtensionExposedIsAServerEvent(t *testing.T) {
	_, err := ValidateServerEvent(EventOfferExtensionExposed, map[string]any{"shows": true})
	connect.AssertEqual(t, nil, err)
	for _, props := range []map[string]any{{}, {"shows": "yes"}, {"shows": true, "surface": "extension"}} {
		_, err := ValidateServerEvent(EventOfferExtensionExposed, props)
		connect.AssertEqual(t, true, err != nil)
	}
	_, err = ValidateClientEvent(EventOfferExtensionExposed, map[string]any{"shows": true})
	connect.AssertEqual(t, true, err != nil)
}
