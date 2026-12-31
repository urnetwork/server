// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

// reengagementContextString shows a context with its outcomes, for a failure.
func reengagementContextString(c ReengagementContext) string {
	outcomes := "nil"
	if c.Outcomes != nil {
		outcomes = fmt.Sprintf("%+v", *c.Outcomes)
	}
	return fmt.Sprintf("%+v outcomes=%s", c, outcomes)
}

// The outcomes and the tier of the country, as the program keeps them.
func reengagementTestOutcomes(t testing.TB, country string) (*onboarding.MailOutcomes, string) {
	outcomes, tier := model.MailOutcomesForCountry(country)
	if outcomes == nil || tier == "" {
		t.Fatalf("no outcomes for %s", country)
	}
	return outcomes, tier
}

// The onboarding row decides every part it has, whatever else is on record:
// the outcomes and the tier its sign-up kept, its platform and its locale. No
// part is a zone of a country: the time zone is the one a device reported,
// else the sign-up hour's frame, else unknown (owner, 2026-12-10: "Rule
// outcomes only").
func TestResolveReengagementContextOnboardingRowFirst(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	client := &model.NetworkClientContext{
		EventPlatform: "ios", EventPlatformAt: &now,
		EventLocale: "fr-FR", EventLocaleAt: &now,
		DeviceSpec: "macOS 26.0 arm64", DeviceSpecAt: &now,
	}
	onb := reengagement.ContextSourceOnboarding
	germany, germanyTier := reengagementTestOutcomes(t, "DE")
	row := &model.NetworkOnboarding{Locale: "de-DE", Platform: "android", Outcomes: germany, PriceTier: germanyTier}
	c := resolveReengagementContext(reengagementContextSources{
		Onboarding: row,
		Client:     client,
	})
	want := ReengagementContext{
		Locale: "de", LocaleSource: onb,
		Platform: "android", PlatformSource: onb,
		Outcomes: germany, PriceTier: germanyTier, OutcomesSource: onb,
	}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("context = %s, want %s", reengagementContextString(c), reengagementContextString(want))
	}

	// purchases in other countries change no part: not the outcomes, and
	// not the zone, which no country places
	c = resolveReengagementContext(reengagementContextSources{
		Onboarding: row,
		AppStore:   keptPurchase("USA"),
		Play:       keptPurchase("BR"),
		Stripe:     keptPurchase("CA"),
		Client:     client,
	})
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("a purchase in another country: context = %s, want %s", reengagementContextString(c), reengagementContextString(want))
	}

	// the sign-up hour places the sends of a reader whose devices reported
	// no zone, in a frame with no zone's name
	signUp := now.Add(-400 * 24 * time.Hour)
	c = resolveReengagementContext(reengagementContextSources{Onboarding: row, SignupAt: &signUp})
	want.TimeZone, want.TimeZoneSource = "", reengagement.ContextSourceSignup
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("the sign-up hour: context = %s, want %s", reengagementContextString(c), reengagementContextString(want))
	}

	// the zone a device reported places them, before the sign-up hour
	c = resolveReengagementContext(reengagementContextSources{
		Onboarding:  row,
		SignupAt:    &signUp,
		MailContext: &model.NetworkMailContext{TimeZone: "Europe/Berlin"},
	})
	want.TimeZone, want.TimeZoneSource = "Europe/Berlin", reengagement.ContextSourceClient
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("a reported zone: context = %s, want %s", reengagementContextString(c), reengagementContextString(want))
	}
}

// The outcomes and the tier: the onboarding row's kept outcomes, else those
// the App Store storefront, else the Play region, else the Stripe card's
// country resolved to, which each purchase kept in place of its country; a
// value that is no country keeps nothing. Only the outcomes and the tier are
// kept, never the country.
func TestResolveReengagementContextOutcomesOrder(t *testing.T) {
	japan, japanTier := reengagementTestOutcomes(t, "JP")
	cases := []struct {
		name    string
		sources reengagementContextSources
		country string
		source  string
	}{
		{"the App Store first", reengagementContextSources{AppStore: keptPurchase("USA"), Play: keptPurchase("BR"), Stripe: keptPurchase("CA")}, "US", reengagement.ContextSourceAppStore},
		{"an alpha-3 storefront in any case", reengagementContextSources{AppStore: keptPurchase("deu")}, "DE", reengagement.ContextSourceAppStore},
		{"Play next", reengagementContextSources{Play: keptPurchase("br"), Stripe: keptPurchase("CA")}, "BR", reengagement.ContextSourcePlay},
		{"the Stripe card last", reengagementContextSources{Stripe: keptPurchase(" ca ")}, "CA", reengagement.ContextSourceStripe},
		{"values that are no country fall through", reengagementContextSources{AppStore: keptPurchase("ZZZ"), Play: keptPurchase("B1"), Stripe: keptPurchase("MX")}, "MX", reengagement.ContextSourceStripe},
		{"the onboarding row's outcomes win", reengagementContextSources{Onboarding: &model.NetworkOnboarding{Outcomes: japan, PriceTier: japanTier}, AppStore: keptPurchase("USA")}, "JP", reengagement.ContextSourceOnboarding},
		{"a row without outcomes falls through", reengagementContextSources{Onboarding: &model.NetworkOnboarding{Locale: "en"}, Play: keptPurchase("IN")}, "IN", reengagement.ContextSourcePlay},
		{"a row whose sign-up country was unknown falls through", reengagementContextSources{Onboarding: &model.NetworkOnboarding{Platform: "ios"}, Stripe: keptPurchase("GB")}, "GB", reengagement.ContextSourceStripe},
		{"no source", reengagementContextSources{}, "", ""},
	}
	for _, c := range cases {
		got := resolveReengagementContext(c.sources)
		var wantOutcomes *onboarding.MailOutcomes
		wantTier := ""
		if c.country != "" {
			wantOutcomes, wantTier = reengagementTestOutcomes(t, c.country)
		}
		if !reflect.DeepEqual(got.Outcomes, wantOutcomes) || got.PriceTier != wantTier || got.OutcomesSource != c.source {
			t.Errorf("%s: %s, want the outcomes and tier %q of %q from %q", c.name, reengagementContextString(got), wantTier, c.country, c.source)
		}
	}

	// Canada's card asks for consent evidence; a no-marketing storefront is
	// no marketing; a country of neither group is neither
	if got := resolveReengagementContext(reengagementContextSources{Stripe: keptPurchase("CA")}); got.Outcomes == nil || !got.Outcomes.EvidenceNeeded || got.Outcomes.NoMarketing {
		t.Errorf("a Canadian card: %s", reengagementContextString(got))
	}
	if got := resolveReengagementContext(reengagementContextSources{AppStore: keptPurchase("IRN")}); got.Outcomes == nil || !got.Outcomes.NoMarketing {
		t.Errorf("an Iranian storefront: %s", reengagementContextString(got))
	}
	if got := resolveReengagementContext(reengagementContextSources{Play: keptPurchase("US")}); got.Outcomes == nil || *got.Outcomes != (onboarding.MailOutcomes{}) {
		t.Errorf("a US region: %s", reengagementContextString(got))
	}
}

// The locale and the platform fall back to the clients' own reports, part by
// part; a client event carries no time zone.
func TestResolveReengagementContextClientReports(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	older := now.Add(-48 * time.Hour)

	c := resolveReengagementContext(reengagementContextSources{
		Client: &model.NetworkClientContext{EventLocale: "pt_br", EventLocaleAt: &older, EventPlatform: "android", EventPlatformAt: &older},
	})
	if c.Locale != "pt-BR" || c.LocaleSource != reengagement.ContextSourceClientEvent {
		t.Errorf("event locale: %+v", c)
	}
	if c.Platform != "android" || c.PlatformSource != reengagement.ContextSourceClientEvent {
		t.Errorf("event platform: %+v", c)
	}
	if c.TimeZone != "" || c.TimeZoneSource != "" {
		t.Errorf("a client report carries no time zone: %+v", c)
	}

	// a row with only a platform outside the events' vocabulary takes the
	// rest from the clients
	c = resolveReengagementContext(reengagementContextSources{
		Onboarding: &model.NetworkOnboarding{Platform: "toaster"},
		Client:     &model.NetworkClientContext{EventLocale: "pt-BR", EventLocaleAt: &older, DeviceSpec: "17.1 iPhone", DeviceSpecAt: &older},
	})
	want := ReengagementContext{
		Locale: "pt-BR", LocaleSource: reengagement.ContextSourceClientEvent,
		Platform: "ios", PlatformSource: reengagement.ContextSourceDevice,
	}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("partial row: %s, want %s", reengagementContextString(c), reengagementContextString(want))
	}

	// a locale that does not normalize is no locale
	c = resolveReengagementContext(reengagementContextSources{Client: &model.NetworkClientContext{EventLocale: "1x", EventLocaleAt: &now}})
	if c.Locale != "" || c.LocaleSource != "" {
		t.Errorf("junk locale: %+v", c)
	}
}

// The platform is the more recent of the newest client event's and the one
// the newest client's device spec names.
func TestResolveReengagementContextPlatformRecency(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	older := now.Add(-48 * time.Hour)
	cases := []struct {
		name     string
		client   model.NetworkClientContext
		platform string
		source   string
	}{
		{"an event only", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &older}, "android", reengagement.ContextSourceClientEvent},
		{"a device only", model.NetworkClientContext{DeviceSpec: "17.1 iPhone", DeviceSpecAt: &older}, "ios", reengagement.ContextSourceDevice},
		{"the device's report is newer", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &older, DeviceSpec: "macOS 26.0 arm64", DeviceSpecAt: &now}, "macos", reengagement.ContextSourceDevice},
		{"the event is newer", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &now, DeviceSpec: "17.1 iPhone", DeviceSpecAt: &older}, "android", reengagement.ContextSourceClientEvent},
		{"a tie goes to the event", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &now, DeviceSpec: "17.1 iPhone", DeviceSpecAt: &now}, "android", reengagement.ContextSourceClientEvent},
		{"a spec that names no platform is no report", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &older, DeviceSpec: "socks5", DeviceSpecAt: &now}, "android", reengagement.ContextSourceClientEvent},
		// the macOS app's "<os version> <model>" names macos
		// (mmm/ONBOARDING-RETENTION.md P6)
		{"the macOS app's spec is a report", model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &older, DeviceSpec: "15.7.9 MacBook Air (M1, 2020)", DeviceSpecAt: &now}, "macos", reengagement.ContextSourceDevice},
		// the Android app's "<os version> <make model>" names Android
		{"the Android app's spec is a report", model.NetworkClientContext{EventPlatform: "ios", EventPlatformAt: &older, DeviceSpec: "16 Samsung Galaxy S24 Ultra", DeviceSpecAt: &now}, "android", reengagement.ContextSourceDevice},
		{"an event platform outside the vocabulary is no report", model.NetworkClientContext{EventPlatform: "toaster", EventPlatformAt: &now}, "", ""},
		{"no report", model.NetworkClientContext{}, "", ""},
	}
	for _, c := range cases {
		client := c.client
		got := resolveReengagementContext(reengagementContextSources{Client: &client})
		if got.Platform != c.platform || got.PlatformSource != c.source {
			t.Errorf("%s: platform %q from %q, want %q from %q", c.name, got.Platform, got.PlatformSource, c.platform, c.source)
		}
	}
	// the onboarding row's platform wins over a newer client report
	got := resolveReengagementContext(reengagementContextSources{
		Onboarding: &model.NetworkOnboarding{Platform: "web"},
		Client:     &model.NetworkClientContext{EventPlatform: "android", EventPlatformAt: &now},
	})
	if got.Platform != "web" || got.PlatformSource != reengagement.ContextSourceOnboarding {
		t.Errorf("row platform: %+v", got)
	}
}

// The outcome sources are the episode event's evidence vocabulary; the event
// carries the outcomes and never a country; and a scan candidate counts once
// per part, an unknown part as unknown.
func TestReengagementContextSourceVocabulary(t *testing.T) {
	if !slices.Equal(reengagement.CountrySources, model.ReengagementCountrySourceValues) {
		t.Fatalf("outcome sources %v, event vocabulary %v", reengagement.CountrySources, model.ReengagementCountrySourceValues)
	}
	for _, source := range reengagement.CountrySources {
		props := map[string]any{"stream": reengagement.StreamLapsed, "no_marketing": false, "no_offer": false, "evidence_needed": true, "country_source": source}
		if _, err := model.ValidateServerEvent(model.EventReengageEpisodeStarted, props); err != nil {
			t.Errorf("source %s: %s", source, err)
		}
	}
	for _, props := range []map[string]any{
		// an episode keeps no country (owner, 2026-12-10: "Rule outcomes
		// only")
		{"stream": reengagement.StreamLapsed, "country": "US", "country_source": reengagement.ContextSourceAppStore},
		{"stream": reengagement.StreamLapsed, "no_marketing": false, "country_source": "ip"},
		{"stream": reengagement.StreamLapsed, "evidence_needed": "yes"},
	} {
		if _, err := model.ValidateServerEvent(model.EventReengageEpisodeStarted, props); err == nil {
			t.Errorf("accepted %v", props)
		}
	}

	parts := []struct {
		part   string
		source string
	}{
		{"outcomes", reengagement.ContextSourceStripe},
		{"locale", reengagement.ContextSourceUnknown},
		{"platform", reengagement.ContextSourceUnknown},
		{"time_zone", reengagement.ContextSourceUnknown},
	}
	stream := "vocabulary_test"
	before := make([]float64, len(parts))
	for i, c := range parts {
		before[i] = testutil.ToFloat64(reengagementContextSourcesTotal.WithLabelValues(stream, c.part, c.source))
	}
	countReengagementContextSources(stream, ReengagementContext{Outcomes: &onboarding.MailOutcomes{}, OutcomesSource: reengagement.ContextSourceStripe})
	for i, c := range parts {
		if got := testutil.ToFloat64(reengagementContextSourcesTotal.WithLabelValues(stream, c.part, c.source)) - before[i]; got != 1 {
			t.Errorf("%s from %s counted %v", c.part, c.source, got)
		}
	}
}

// The context read from what the server keeps: the store countries the
// purchase paths now record, the Stripe card country, the clients' event and
// device reports, the zone a device reported, the network's creation time,
// and the onboarding row with the outcomes its sign-up kept; and the mail
// policy's verdict on it. A row the release before wrote keeps a country and
// a zone: the outcomes and the tier are read from its country until the
// country is replaced, and its zone places nothing.
func TestReengagementContextFromStoredSources(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		day := 24 * time.Hour

		newNetwork := func(name string) (server.Id, *session.ClientSession) {
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			return networkId, session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
		}
		addRenewal := func(renewal *model.SubscriptionRenewal, record func(tx server.PgTx)) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, renewal))
				record(tx)
			})
		}
		addApple := func(networkId server.Id, transactionId string, start time.Time, storefront string) {
			renewal := &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          start,
				EndTime:            start.Add(30 * day),
				SubscriptionMarket: model.SubscriptionMarketApple,
				TransactionId:      transactionId,
			}
			addRenewal(renewal, func(tx server.PgTx) {
				appleRecordOnboardingInTx(tx, ctx, &validatedAppleTransaction{
					networkId:     networkId,
					transactionId: transactionId,
					storefront:    storefront,
				})
			})
		}
		addPlay := func(networkId server.Id, clientSession *session.ClientSession, purchaseToken string, start time.Time, region string) {
			renewal := &model.SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   model.SubscriptionTypeSupporter,
				StartTime:          start,
				EndTime:            start.Add(30 * day),
				PurchaseToken:      purchaseToken,
				SubscriptionMarket: model.SubscriptionMarketGoogle,
			}
			addRenewal(renewal, func(tx server.PgTx) {
				playRecordOnboardingInTx(tx, clientSession, &PlaySubscription{RegionCode: region}, renewal)
			})
		}
		addStripe := func(networkId server.Id, clientSession *session.ClientSession, country string) {
			customerId := "cus_" + networkId.String()
			server.Raise(model.CreateStripeCustomer(customerId, clientSession))
			if !model.SetStripeCustomerBillingCountry(ctx, customerId, country) {
				t.Fatalf("billing country %s not recorded", country)
			}
		}
		addEvent := func(networkId server.Id, name string, at time.Time, platform string, locale string) {
			server.Raise(model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
				NetworkId: networkId,
				Name:      name,
				At:        at,
				Platform:  platform,
				Locale:    locale,
			}))
		}
		addDevice := func(networkId server.Id, spec string, createTime time.Time, authTime time.Time) {
			clientId := server.NewId()
			model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "device", spec)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_client SET create_time = $2, auth_time = $3 WHERE client_id = $1`,
					clientId,
					createTime,
					authTime,
				))
			})
		}
		expect := func(name string, networkId server.Id, want ReengagementContext) {
			if got := reengagementContext(ctx, networkId); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: context %s, want %s", name, reengagementContextString(got), reengagementContextString(want))
			}
		}
		onb := reengagement.ContextSourceOnboarding
		country := reengagement.ContextSourceCountry
		// every network is created now, and the sign-up hour places the
		// sends of one whose devices reported no zone
		signup := reengagement.ContextSourceSignup
		outcomesOf := func(c string) (*onboarding.MailOutcomes, string) {
			return reengagementTestOutcomes(t, c)
		}

		// enrolled in onboarding: the row decides, though an App Store row
		// names another country; no country places the sends, which go at
		// the sign-up hour
		germany, germanyTier := outcomesOf("DE")
		enrolledId, _ := newNetwork("enrolled")
		if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
			NetworkId: enrolledId, CreatedAt: now, Email: true,
			Platform: "android", Locale: "de-DE", Outcomes: germany, PriceTier: germanyTier,
		}) {
			t.Fatal("onboarding row not created")
		}
		addApple(enrolledId, "enrolled-1", now.Add(-10*day), "USA")
		enrolled := ReengagementContext{
			Locale: "de", LocaleSource: onb,
			TimeZoneSource: signup,
			Platform:       "android", PlatformSource: onb,
			Outcomes: germany, PriceTier: germanyTier, OutcomesSource: onb,
		}
		expect("enrolled", enrolledId, enrolled)
		// the onboarding campaign's own row is untouched and keeps no
		// country and no zone, and the purchase's price tier is still
		// recorded beside its country
		if row := model.GetNetworkOnboarding(ctx, enrolledId); row == nil || !reflect.DeepEqual(row.Outcomes, germany) || row.PriceTier != germanyTier || row.Locale != "de-DE" || row.Platform != "android" {
			t.Errorf("onboarding row changed: %+v", row)
		}
		var rowCountry, rowZone string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT country, time_zone FROM network_onboarding WHERE network_id = $1`, enrolledId).Scan(&rowCountry, &rowZone))
		})
		if rowCountry != "" || rowZone != "" {
			t.Errorf("the onboarding row kept a place: %q %q", rowCountry, rowZone)
		}
		if tier := model.GetLatestSubscriptionPriceTier(ctx, enrolledId); tier == "" {
			t.Error("the App Store purchase lost its price tier")
		}
		// the zone a device reported places the sends
		if !model.RecordNetworkMailContext(ctx, enrolledId, &model.NetworkMailContextReport{TimeZone: "Europe/Berlin"}, now, onboarding.DefaultMailContextSettings()) {
			t.Fatal("the device zone was not recorded")
		}
		enrolled.TimeZone, enrolled.TimeZoneSource = "Europe/Berlin", reengagement.ContextSourceClient
		expect("enrolled with a device zone", enrolledId, enrolled)

		// older than the program, with every purchase source: the latest App
		// Store row that carries a storefront, though Play and Stripe are on
		// record, Play's row is the newest purchase, and the newest App Store
		// row was credited without one
		storesId, storesSession := newNetwork("stores")
		addApple(storesId, "stores-1", now.Add(-90*day), "DEU")
		addApple(storesId, "stores-2", now.Add(-60*day), "usa")
		addApple(storesId, "stores-3", now.Add(-30*day), "")
		addPlay(storesId, storesSession, "stores-play", now.Add(-5*day), "BR")
		addStripe(storesId, storesSession, "ca")
		if appStore, play := model.NetworkStoreOutcomes(ctx, storesId); !reflect.DeepEqual(appStore, keptPurchase("US")) || !reflect.DeepEqual(play, keptPurchase("BR")) {
			t.Errorf("store outcomes %+v, %+v", appStore, play)
		}
		// the purchase country writes the mail, and places none of it
		unitedStates, unitedStatesTier := outcomesOf("US")
		expect("stores", storesId, ReengagementContext{
			Locale: "en", LocaleSource: country,
			TimeZoneSource: signup,
			Outcomes:       unitedStates, PriceTier: unitedStatesTier, OutcomesSource: reengagement.ContextSourceAppStore,
		})

		// Play, then the Stripe card
		playId, playSession := newNetwork("play")
		addPlay(playId, playSession, "play-1", now.Add(-40*day), "br")
		addStripe(playId, playSession, "CA")
		brazil, brazilTier := outcomesOf("BR")
		expect("play", playId, ReengagementContext{
			Locale: "pt-BR", LocaleSource: country,
			TimeZoneSource: signup,
			Outcomes:       brazil, PriceTier: brazilTier, OutcomesSource: reengagement.ContextSourcePlay,
		})

		stripeId, stripeSession := newNetwork("stripe")
		addStripe(stripeId, stripeSession, "ca")
		canada, canadaTier := outcomesOf("CA")
		expect("stripe", stripeId, ReengagementContext{
			Locale: "en", LocaleSource: country,
			TimeZoneSource: signup,
			Outcomes:       canada, PriceTier: canadaTier, OutcomesSource: reengagement.ContextSourceStripe,
		})

		// the App Store webhook's credit records the signed transaction's
		// storefront (alpha-3) on the renewal row it writes
		_, restoreNotices := model.Testing_CaptureSalesPaymentNotices()
		t.Cleanup(restoreNotices)
		webhookId, _ := newNetwork("webhook")
		claims := appleSandboxRevenueClaims(webhookId, "2000000000009901", "Production", now.Truncate(time.Millisecond))
		claims["storefront"] = "DEU"
		processed, err := ProcessAppleNotification(ctx, appleSandboxRevenueNotification(claims, now.Truncate(time.Millisecond)), appleSandboxRevenueProductIds)
		if err != nil || !processed {
			t.Fatalf("the App Store purchase was not credited: processed=%t err=%v", processed, err)
		}
		expect("webhook", webhookId, ReengagementContext{
			Locale: "de", LocaleSource: country,
			TimeZoneSource: signup,
			Outcomes:       germany, PriceTier: germanyTier, OutcomesSource: reengagement.ContextSourceAppStore,
		})

		// nothing on record: every part unknown but the sign-up hour
		unknownId, _ := newNetwork("unknown")
		expect("unknown", unknownId, ReengagementContext{TimeZoneSource: signup})

		// the clients' reports: the newest client event with a locale, and the
		// device spec of the newest client, which reported after the newest
		// event; the server's own events are not client reports
		devicesId, _ := newNetwork("devices")
		addEvent(devicesId, model.EventPurchaseStarted, now.Add(-10*day), "android", "pt_BR")
		addEvent(devicesId, model.EventFeedbackSubmitted, now.Add(-5*day), "android", "")
		addEvent(devicesId, model.EventReengageExit, now.Add(-1*day), "windows", "")
		addDevice(devicesId, "17.1 iPhone", now.Add(-30*day), now.Add(-30*day))
		addDevice(devicesId, "macOS 26.0 arm64", now.Add(-20*day), now.Add(-2*day))
		expect("devices", devicesId, ReengagementContext{
			Locale: "pt-BR", LocaleSource: reengagement.ContextSourceClientEvent,
			TimeZoneSource: signup,
			Platform:       "macos", PlatformSource: reengagement.ContextSourceDevice,
		})

		// an event newer than the newest client's last authentication wins
		eventsId, _ := newNetwork("events")
		addDevice(eventsId, "17.1 iPhone", now.Add(-40*day), now.Add(-20*day))
		addEvent(eventsId, model.EventOfferScreenShown, now.Add(-2*day), "android", "es-419")
		expect("events", eventsId, ReengagementContext{
			Locale: "es-419", LocaleSource: reengagement.ContextSourceClientEvent,
			TimeZoneSource: signup,
			Platform:       "android", PlatformSource: reengagement.ContextSourceClientEvent,
		})

		// the newest client's spec names no platform: an older device's
		// does not stand in for it
		newestId, _ := newNetwork("newest")
		addDevice(newestId, "17.1 iPhone", now.Add(-40*day), now.Add(-1*day))
		addDevice(newestId, "socks5", now.Add(-3*day), now.Add(-3*day))
		expect("newest", newestId, ReengagementContext{TimeZoneSource: signup})

		// an onboarding row that kept no outcomes (its sign-up country was
		// unknown) takes them from a purchase; the rest falls back
		partialId, partialSession := newNetwork("partial")
		if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
			NetworkId: partialId, CreatedAt: now, Email: true,
		}) {
			t.Fatal("onboarding row not created")
		}
		addPlay(partialId, partialSession, "partial-play", now.Add(-20*day), "BR")
		addEvent(partialId, model.EventConnectFirst, now.Add(-3*day), "android", "pt-BR")
		expect("partial", partialId, ReengagementContext{
			Locale: "pt-BR", LocaleSource: reengagement.ContextSourceClientEvent,
			TimeZoneSource: signup,
			Platform:       "android", PlatformSource: reengagement.ContextSourceClientEvent,
			Outcomes: brazil, PriceTier: brazilTier, OutcomesSource: reengagement.ContextSourcePlay,
		})

		// a row the release before wrote, with the sign-up address's country
		// and zone: the outcomes and the tier are its country's, and its zone
		// places nothing
		legacyId, _ := newNetwork("legacy")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_onboarding (network_id, created_at, email, platform, country, time_zone) VALUES ($1, $2, true, 'android', 'DE', 'Europe/Berlin')`,
				legacyId,
				now,
			))
		})
		expect("legacy", legacyId, ReengagementContext{
			TimeZoneSource: signup,
			Platform:       "android", PlatformSource: onb,
			Outcomes: germany, PriceTier: germanyTier, OutcomesSource: onb,
		})

		// the purchase paths keep no country: only what it resolves to
		keptPurchaseCountries := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT (SELECT count(*) FROM subscription_renewal WHERE country IS NOT NULL) + (SELECT count(*) FROM stripe_customer WHERE billing_country IS NOT NULL)`,
				).Scan(&count))
			})
			return
		}
		if kept := keptPurchaseCountries(); kept != 0 {
			t.Errorf("%d purchases keep a country", kept)
		}
		// a purchase the release before recorded keeps its country and no
		// outcomes: it is read from the country until the replacement fills
		// its outcomes and removes the country, and reads the same after
		legacyPurchaseId, legacyPurchaseSession := newNetwork("legacypurchase")
		addPlay(legacyPurchaseId, legacyPurchaseSession, "legacy-play", now.Add(-20*day), "")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE subscription_renewal SET country = 'JP' WHERE network_id = $1`, legacyPurchaseId))
		})
		japan, japanTier := outcomesOf("JP")
		legacyPurchase := ReengagementContext{
			Locale: "ja", LocaleSource: country,
			TimeZoneSource: signup,
			Outcomes:       japan, PriceTier: japanTier, OutcomesSource: reengagement.ContextSourcePlay,
		}
		expect("a purchase the release before recorded", legacyPurchaseId, legacyPurchase)
		if replaced := model.ReplaceKeptPurchaseCountries(ctx, false); replaced != 1 {
			t.Errorf("replaced %d purchase countries, want 1", replaced)
		}
		expect("a purchase the release before recorded, replaced", legacyPurchaseId, legacyPurchase)
		if kept := keptPurchaseCountries(); kept != 0 {
			t.Errorf("%d purchases keep a country after the replacement", kept)
		}

		// the mail policy: a pre-program network without consent evidence may
		// be mailed once a purchase names a country outside the evidence
		// regions; with no country it is refused, and so is a Canadian card
		// (owner, 2026-12-10: Canada joins the consent-evidence group)
		if exit := reengagementPolicyExit(ctx, storesId, reengagement.StreamLapsed, reengagementContext(ctx, storesId).Outcomes); exit != "" {
			t.Errorf("a store country outside the evidence regions refused: %s", exit)
		}
		if exit := reengagementPolicyExit(ctx, unknownId, reengagement.StreamLapsed, reengagementContext(ctx, unknownId).Outcomes); exit != onboarding.ExitConsentEvidence {
			t.Errorf("an unknown country: exit %q, want %q", exit, onboarding.ExitConsentEvidence)
		}
		if exit := reengagementPolicyExit(ctx, stripeId, reengagement.StreamLapsed, reengagementContext(ctx, stripeId).Outcomes); exit != onboarding.ExitConsentEvidence {
			t.Errorf("a Canadian card: exit %q, want %q", exit, onboarding.ExitConsentEvidence)
		}
	})
}
