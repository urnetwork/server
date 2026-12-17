// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

// What a purchase in the country keeps in place of the country, as the
// purchase paths record it (model.PurchaseOutcomes); nil for no country.
func keptPurchase(country string) *model.PurchaseOutcomes {
	return model.PurchaseOutcomesForCountry(country)
}

// A device's zone counts only when mail can be placed in it: a zone the time
// package loads that is not UTC, which a server, an emulator or a hardened
// browser reports for a reader whose own zone has a name.
func TestUsableReportedTimeZone(t *testing.T) {
	for _, zone := range []string{"America/Chicago", "Asia/Kolkata", "Atlantic/Reykjavik", "Africa/Abidjan", "Etc/GMT+5", " Asia/Tokyo "} {
		if got := usableReportedTimeZone(zone); got == "" {
			t.Errorf("%q is not usable", zone)
		}
	}
	for _, zone := range []string{"", "UTC", "utc", "Etc/UTC", "Etc/UCT", "GMT", "Etc/GMT", "Etc/GMT+0", "Universal", "Zulu", "Factory", "Local", "Mars/Olympus_Mons", "America/" + string(make([]byte, 64))} {
		if got := usableReportedTimeZone(zone); got != "" {
			t.Errorf("%q is usable as %q", zone, got)
		}
	}
}

// The zone: the device's own setting first, even where the onboarding row has
// exited and a purchase names another country; else the sign-up hour, the
// time of day the network was created; then nothing. No country places a
// zone, and no row keeps one (owner, 2026-12-10: "Rule outcomes only"):
// before, the sign-up address's zone and a purchase's or the address's
// country placed the reader.
func TestResolveMailReaderTimeZoneChain(t *testing.T) {
	signUp := time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC)
	exited := signUp.Add(time.Hour)
	closedRow := &model.NetworkOnboarding{CreatedAt: signUp, ExitReason: onboarding.ExitHoldout, ExitedAt: &exited}
	cases := []struct {
		name     string
		sources  mailReaderSources
		timeZone string
		source   string
	}{
		{
			"the device's zone, though the onboarding row has exited",
			mailReaderSources{MailContext: &model.NetworkMailContext{TimeZone: "America/Chicago"}, Onboarding: closedRow, AppStore: keptPurchase("JPN"), SignupAt: &signUp},
			"America/Chicago", reengagement.ContextSourceClient,
		},
		{
			"a device that reported UTC is no zone: the sign-up hour",
			mailReaderSources{MailContext: &model.NetworkMailContext{TimeZone: "Etc/UTC"}, Onboarding: closedRow, SignupAt: &signUp},
			"", reengagement.ContextSourceSignup,
		},
		{
			"a purchase's country places no zone",
			mailReaderSources{Onboarding: closedRow, Play: keptPurchase("JP"), Stripe: keptPurchase("de"), SignupAt: &signUp},
			"", reengagement.ContextSourceSignup,
		},
		{
			"the sign-up hour without an onboarding row",
			mailReaderSources{AppStore: keptPurchase("USA"), SignupAt: &signUp},
			"", reengagement.ContextSourceSignup,
		},
		{"nothing", mailReaderSources{Play: keptPurchase("KR")}, "", ""},
	}
	for _, c := range cases {
		r := resolveMailReader(c.sources, 10, 0)
		if r.TimeZone != c.timeZone || r.TimeZoneSource != c.source {
			t.Errorf("%s: %q from %q, want %q from %q", c.name, r.TimeZone, r.TimeZoneSource, c.timeZone, c.source)
		}
	}
	// the sign-up hour's frame places a send at the sign-up's time of day,
	// with the whole window, and writes its dates in UTC
	r := resolveMailReader(mailReaderSources{SignupAt: &signUp, Play: keptPurchase("US")}, 10, 0)
	if local := signUp.In(r.SendZone.Loc()); local.Hour() != 10 || local.Minute() != 0 || !r.SendZone.Frame {
		t.Errorf("sign-up frame %+v places the sign-up at %s", r.SendZone, local)
	}
	if r.SendZone.OpenLater != 0 || r.SendZone.CloseEarlier != 0 || r.SendZone.DisplayLocation() != time.UTC {
		t.Errorf("sign-up frame %+v", r.SendZone)
	}
}

// The languages: the device's list, the onboarding row's locale, the newest
// client event's, in that order, then the language a purchase's country
// resolved to, which the purchase kept in place of the country.
func TestResolveMailReaderLanguages(t *testing.T) {
	r := resolveMailReader(mailReaderSources{
		MailContext: &model.NetworkMailContext{Languages: []string{"ca-ES", "es"}},
		Onboarding:  &model.NetworkOnboarding{Locale: "en-US", Outcomes: &onboarding.MailOutcomes{EvidenceNeeded: true}, PriceTier: "standard"},
		EventLocale: "fr_FR",
		Stripe:      keptPurchase("MX"),
	}, 10, 0)
	tags := []string{}
	for _, candidate := range r.Languages.Candidates {
		tags = append(tags, candidate.Tag+"/"+candidate.Source)
	}
	if want := []string{"ca-ES/client", "es/client", "en-US/onboarding", "fr-FR/client_event"}; !slices.Equal(tags, want) {
		t.Errorf("candidates %v, want %v", tags, want)
	}
	if r.Languages.CountryLanguage != "es-MX" || r.Languages.CountrySource != reengagement.ContextSourceCountry {
		t.Errorf("country language %q from %q", r.Languages.CountryLanguage, r.Languages.CountrySource)
	}
	settings := onboarding.DefaultMailLanguageSettings()
	if locale, source := onboarding.ChooseTemplateLocale(r.Languages, onboarding.EmailLocales, settings); locale != "es" || source != reengagement.ContextSourceClient {
		t.Errorf("the Catalan reader who lists Spanish reads %q from %q", locale, source)
	}
}

// Readers in Japan and Korea known only by a purchase's country get Japanese
// and Korean; a reader in Switzerland gets English. Until 2026-11-13 the
// resolver never fell back to the country and every one of them got English.
// A purchase keeps the language its country resolves to, never the country,
// and the sign-up address's country is not kept (owner, 2026-12-10), so a
// sign-up row's outcomes choose no language.
func TestCountryOnlyReadersGetTheirLanguage(t *testing.T) {
	for _, c := range []struct {
		name    string
		sources reengagementContextSources
		locale  string
	}{
		{"Japan by the App Store", reengagementContextSources{AppStore: keptPurchase("JPN")}, "ja"},
		{"Japan by a Stripe card", reengagementContextSources{Stripe: keptPurchase("jp")}, "ja"},
		{"Korea by Play", reengagementContextSources{Play: keptPurchase("kr")}, "ko"},
	} {
		got := resolveReengagementContext(c.sources)
		if got.Locale != c.locale || got.LocaleSource != reengagement.ContextSourceCountry {
			t.Errorf("%s: %q from %q, want %q from the country", c.name, got.Locale, got.LocaleSource, c.locale)
		}
	}
	got := resolveReengagementContext(reengagementContextSources{Stripe: keptPurchase("CH")})
	if got.Locale != "" || got.LocaleSource != "" {
		t.Errorf("Switzerland: %q from %q, want English", got.Locale, got.LocaleSource)
	}
	reader := resolveMailReader(mailReaderSources{Stripe: keptPurchase("CH")}, 10, 0)
	if locale, _ := onboarding.ChooseTemplateLocale(reader.Languages, onboarding.EmailLocales, onboarding.DefaultMailLanguageSettings()); locale != "en" {
		t.Errorf("Switzerland reads %q", locale)
	}
	signupOnly := resolveReengagementContext(reengagementContextSources{Onboarding: &model.NetworkOnboarding{Outcomes: &onboarding.MailOutcomes{}, PriceTier: "standard"}})
	if signupOnly.Locale != "" || signupOnly.LocaleSource != "" {
		t.Errorf("a sign-up's outcomes chose %q from %q", signupOnly.Locale, signupOnly.LocaleSource)
	}
}

// A reader whose devices reported no zone is mailed around the sign-up hour
// on every step of an episode, all year: the scan's first step at the
// sign-up's time of day, or inside the window around it once that has passed;
// the later steps at the sign-up's time of day on their days; and a step the
// one-email-a-week rule defers to any minute, inside that window. A purchase's
// country places no zone (owner, 2026-12-10): before, a US purchase placed the
// reader in the US's narrowed window.
func TestReengagementSendsKeepTheSignUpHour(t *testing.T) {
	s := reengagement.DefaultSchedule
	// a sign-up at 01:20 UTC: 20:20 the day before in New York
	signUp := time.Date(2025, 6, 3, 1, 20, 0, 0, time.UTC)
	reader := resolveMailReader(mailReaderSources{AppStore: keptPurchase("USA"), SignupAt: &signUp}, s.SendHour, 0)
	if reader.TimeZoneSource != reengagement.ContextSourceSignup {
		t.Fatalf("the zone came from %q", reader.TimeZoneSource)
	}
	zone := reader.SendZone
	w, err := onboarding.ParseSendWindow(s.SendWindow)
	if err != nil {
		t.Fatal(err)
	}
	inWindow := func(what string, at time.Time) {
		local := at.In(zone.Loc())
		minutes := local.Hour()*60 + local.Minute()
		if minutes < w.StartHour*60+w.StartMinute || w.EndHour*60+w.EndMinute < minutes {
			t.Fatalf("%s goes at %s, %s in the sign-up frame", what, at, local.Format("15:04"))
		}
	}
	atSignUpHour := func(what string, at time.Time) {
		if at.UTC().Hour() != signUp.Hour() || at.UTC().Minute() != signUp.Minute() {
			t.Fatalf("%s goes at %s, not at the sign-up's %s", what, at, signUp.Format("15:04"))
		}
	}
	for scan := time.Date(2026, 1, 1, 2, 30, 0, 0, time.UTC); scan.Year() == 2026; scan = scan.AddDate(0, 0, 1) {
		inWindow("R1", reengagement.SendAtZone(scan, 0, zone, s, scan))
		atSignUpHour("R2", reengagement.SendAtZone(scan, s.R2AfterR1Days, zone, s, scan))
		atSignUpHour("R3", reengagement.SendAtZone(scan, s.R3Day, zone, s, scan))
		for minute := 0; minute < 24*60; minute += 37 {
			due := scan.Add(time.Duration(minute) * time.Minute)
			inWindow("a deferred step", reengagement.SendAtZone(due, 0, zone, s, due))
		}
	}
}

// An onboarding reader whose devices reported no zone keeps the sign-up's own
// time of day: a sign-up at 01:00 UTC (20:00 in New York) gets its emails at
// 01:00 UTC, not at 08:00 UTC (03:00 in New York) as the UTC clamp placed
// them.
func TestOnboardingUnknownZoneKeepsTheSignUpTimeOfDay(t *testing.T) {
	signUp := time.Date(2026, 11, 3, 1, 0, 0, 0, time.UTC)
	window := onboarding.DefaultSendWindow
	hour, minute := window.Middle()
	zone := resolveMailReader(mailReaderSources{
		Onboarding: &model.NetworkOnboarding{CreatedAt: signUp},
		SignupAt:   &signUp,
	}, hour, minute).SendZone
	for _, day := range []int{1, 3, 5} {
		at := onboarding.SendAt(signUp, day, zone.Loc(), zone.Window(window))
		if want := signUp.AddDate(0, 0, day); !at.Equal(want) {
			t.Errorf("day %d at %s, want %s", day, at, want)
		}
	}
	// a late step goes within half a window of that time of day, never at
	// the other side of the clock
	late := onboarding.DueSendAt(signUp.Add(12*time.Hour), zone.Loc(), zone.Window(window))
	if offset := late.Sub(signUp.Add(24 * time.Hour)); offset < -6*time.Hour-30*time.Minute || 0 < offset {
		t.Errorf("a step due at 13:00 UTC goes at %s", late)
	}
	// the dates in the emails stay in UTC
	if zone.DisplayLocation() != time.UTC {
		t.Error("a frame writes its dates in its own offset")
	}
	// the UTC clamp it replaces
	if before := onboarding.SendAt(signUp, 1, time.UTC, window); before.Hour() != 8 {
		t.Fatalf("the clamp placed it at %s", before)
	}
}

// A request reports its languages in order: the client's list, its locale,
// then a browser's whole Accept-Language; and its app build from
// X-UR-ClientInfo, else its device spec.
func TestMailReportLanguagesAndClient(t *testing.T) {
	clientSession := session.NewLocalClientSession(context.Background(), "", nil)
	defer clientSession.Cancel()
	clientSession.Header = map[string][]string{"Accept-Language": {"ca-ES,es;q=0.9"}}
	settings := onboarding.DefaultMailContextSettings()
	if got := mailReportLanguages(clientSession, []string{"pt_BR", "en"}, "pt-BR", settings); !slices.Equal(got, []string{"pt-BR", "en", "ca-ES", "es"}) {
		t.Errorf("languages %v", got)
	}
	if got := mailReportLanguages(nil, nil, "ja-JP", settings); !slices.Equal(got, []string{"ja-JP"}) {
		t.Errorf("an app's locale %v", got)
	}

	clientSession.ClientInfo = session.ParseClientInfo(`{"v":1,"device_type":"android","app_version":"2026.10.15-1072765730","distribution":"play"}`, "")
	if client := mailReportClient(clientSession, "16 samsung galaxy"); client == nil || client.Platform != "android" || client.Distribution != "play" || client.AppVersion != "2026.10.15-1072765730" {
		t.Errorf("client %+v", client)
	}
	clientSession.ClientInfo = session.UnknownClientInfo()
	if client := mailReportClient(clientSession, "17.1 iPhone"); client == nil || client.Platform != "ios" || client.Distribution != "" {
		t.Errorf("a spec's client %+v", client)
	}
	if client := mailReportClient(clientSession, "socks5"); client != nil {
		t.Errorf("a spec without a platform: %+v", client)
	}
}

// The device's zone and language reach the re-engagement context after the
// network's onboarding row has exited. auth-client used to store them only in
// a running onboarding row: a holdout, a device-path network or one that
// finished onboarding kept neither, and was mailed at 10:00 UTC in English.
func TestAuthClientKeepsTheDeviceContextAfterOnboardingExits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-mail-context-exited", userId)
		now := server.NowUtc()
		if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{
			NetworkId: networkId, CreatedAt: now.Add(-60 * 24 * time.Hour), Email: true,
			ExitReason: onboarding.ExitHoldout, ExitedAt: &now,
		}) {
			t.Fatal("onboarding fixture")
		}
		clientSession := session.NewLocalClientSession(ctx, "", &session.ByJwt{NetworkId: networkId, UserId: userId})
		defer clientSession.Cancel()
		clientSession.ClientInfo = session.ParseClientInfo(`{"v":1,"device_type":"ios","app_version":"2026.9.9","distribution":"app_store"}`, "")

		recordAuthNetworkClientOnboarding(&model.AuthNetworkClientArgs{
			DeviceSpec: "18.1 iphone 16 pro",
			TimeZone:   "America/Chicago",
			Locale:     "ja-JP",
		}, clientSession)

		status := ReengagementNetworkStatus(ctx, networkId)
		if status.Context.TimeZone != "America/Chicago" || status.Context.TimeZoneSource != reengagement.ContextSourceClient {
			t.Errorf("time zone %q from %q, want the device's", status.Context.TimeZone, status.Context.TimeZoneSource)
		}
		if status.Context.Locale != "ja" || status.Context.LocaleSource != reengagement.ContextSourceClient {
			t.Errorf("locale %q from %q, want the device's", status.Context.Locale, status.Context.LocaleSource)
		}
		mailContext := model.GetNetworkMailContext(ctx, networkId)
		if mailContext == nil || len(mailContext.Clients) != 1 || mailContext.Clients[0].Platform != "ios" || mailContext.Clients[0].Distribution != "app_store" || mailContext.Clients[0].AppVersion != "2026.9.9" {
			t.Errorf("mail context %+v", mailContext)
		}
		// the exited row itself takes nothing, as before
		if row := model.GetNetworkOnboarding(ctx, networkId); row.Locale != "" {
			t.Errorf("the exited row changed: %+v", row)
		}

		// a device that reports UTC leaves the zone as it was
		recordAuthNetworkClientOnboarding(&model.AuthNetworkClientArgs{DeviceSpec: "linux", TimeZone: "Etc/UTC"}, clientSession)
		if mailContext := model.GetNetworkMailContext(ctx, networkId); mailContext.TimeZone != "America/Chicago" {
			t.Errorf("UTC replaced the zone: %q", mailContext.TimeZone)
		}
	})
}

// A sign-up keeps the zone and the whole language list it reported, each
// language as the template locale it resolves to (Catalan has none), before
// the enrollment that places E1, so E1 goes at the sign-up's time of day in
// that zone; a sign-in keeps its own for the network its token names.
func TestSignUpAndSignInKeepTheMailContext(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		userId := server.NewId()
		userAuth := model.Testing_CreateNetwork(ctx, networkId, "synthetic-mail-context-signup", userId)
		createSession := session.NewLocalClientSession(ctx, "", nil)
		defer createSession.Cancel()
		createSession.Header = map[string][]string{"Accept-Language": {"ca-ES,es;q=0.9,en;q=0.8"}}
		result := &model.NetworkCreateResult{Network: &model.NetworkCreateResultNetwork{NetworkId: networkId}, UserAuth: &userAuth}

		recordNetworkCreateMailContextPostPrimary(result, &model.NetworkCreateArgs{TimeZone: "Europe/Madrid"}, createSession)
		mailContext := model.GetNetworkMailContext(ctx, networkId)
		if mailContext == nil || mailContext.TimeZone != "Europe/Madrid" || !slices.Equal(mailContext.Languages, []string{"es", "en"}) {
			t.Fatalf("sign-up mail context %+v", mailContext)
		}
		enrollNetworkCreateOnboardingPostPrimary(result, createSession)
		row := model.GetNetworkOnboarding(ctx, networkId)
		if row == nil || row.NextSendAt == nil {
			t.Fatalf("enrollment %+v", row)
		}
		madrid, _ := time.LoadLocation("Europe/Madrid")
		hour, minute := onboarding.DefaultSendWindow.Middle()
		if local := row.NextSendAt.In(madrid); local.Hour() < 8 || 21 < local.Hour() || (local.Hour() == 21 && 0 < local.Minute()) {
			t.Errorf("E1 at %s in Madrid (window middle %02d:%02d)", local, hour, minute)
		}
		reader := onboardingMailReader(ctx, row)
		if reader.TimeZone != "Europe/Madrid" || reader.TimeZoneSource != reengagement.ContextSourceClient {
			t.Errorf("onboarding reader zone %q from %q", reader.TimeZone, reader.TimeZoneSource)
		}

		signInSession := session.NewLocalClientSession(ctx, "", nil)
		defer signInSession.Cancel()
		token := session.NewByJwt(networkId, userId, "synthetic-mail-context-signup", false, false).Testing_Sign()
		recordSignInMailContext(signInSession, token, "Asia/Tokyo", []string{"ja-JP"})
		mailContext = model.GetNetworkMailContext(ctx, networkId)
		if mailContext.TimeZone != "Asia/Tokyo" || !slices.Equal(mailContext.Languages, []string{"ja"}) {
			t.Errorf("sign-in mail context %+v", mailContext)
		}
		otherId := server.NewId()
		recordSignInMailContext(signInSession, "synthetic-invalid-token", "Asia/Seoul", []string{"ko"})
		if model.GetNetworkMailContext(ctx, otherId) != nil {
			t.Error("an invalid token recorded a mail context")
		}
		if mailContext := model.GetNetworkMailContext(ctx, networkId); mailContext.TimeZone != "Asia/Tokyo" {
			t.Errorf("an invalid token changed the network's zone: %q", mailContext.TimeZone)
		}
	})
}

// An onboarding step that waits for the offer's last day is placed in the
// zone the device reported, though the row recorded none: the step used the
// row's zone alone and placed the reader by UTC.
func TestOnboardingStepPlacesInTheDeviceZone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-mail-context-step", server.NewId())
		now := server.NowUtc()
		createdAt := now.Add(-4 * 24 * time.Hour)
		if !model.CreateNetworkOnboarding(ctx, &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: createdAt,
			Email: true, Path: onboarding.PathA, NextStep: onboarding.StepE3, NextSendAt: &now}) {
			t.Fatal("campaign fixture missing")
		}
		// E3a goes only to a network that connected (owner 2026-11-30: offers
		// only to connected networks): this one connected on its first day
		server.Raise(model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
			NetworkId: networkId,
			Name:      model.EventConnectDay,
			At:        createdAt.Add(time.Hour),
		}))
		if !model.RecordNetworkMailContext(ctx, networkId, &model.NetworkMailContextReport{TimeZone: "Asia/Tokyo"}, now, onboarding.DefaultMailContextSettings()) {
			t.Fatal("mail context fixture missing")
		}
		if _, created, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
			NetworkId: networkId, IssuedBy: model.OnboardingOfferIssuedByInApp, Surface: "final_screen",
			Tier: "standard", PercentOff: 25, MonthsFree: 3, Validity: 3 * 24 * time.Hour,
		}); err != nil || !created {
			t.Fatal("offer fixture", err)
		}
		// the offer ends at 18:00 UTC three days on, 03:00 in Tokyo: its last
		// chance is 18:00 the day before in UTC, and 08:00 (the window's
		// opening) in Tokyo, whatever the hour the test runs at
		day := time.Date(now.Year(), now.Month(), now.Day(), 18, 0, 0, 0, time.UTC)
		expiresAt := day.AddDate(0, 0, 3)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_onboarding_offer SET expires_at = $2 WHERE network_id = $1`, networkId, expiresAt))
		})
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()

		result, err := OnboardingCampaignStep(&OnboardingCampaignStepArgs{NetworkId: networkId, Step: onboarding.StepE3}, owner)
		if err != nil {
			t.Fatal(err)
		}
		tokyo, _ := time.LoadLocation("Asia/Tokyo")
		want := onboarding.LastChanceAt(expiresAt, tokyo, onboarding.DefaultSendWindow)
		if !want.Equal(time.Date(day.Year(), day.Month(), day.Day()+2, 23, 0, 0, 0, time.UTC)) {
			t.Fatalf("Tokyo's last chance is %s", want)
		}
		if result.Action != onboarding.ActionDefer || result.NextSendAt == nil || !result.NextSendAt.Equal(want) {
			t.Fatalf("e3a deferral %+v, want %s (08:00 in Tokyo)", result, want)
		}
		if utc := onboarding.LastChanceAt(expiresAt, time.UTC, onboarding.DefaultSendWindow); utc.Equal(want) {
			t.Fatal("the fixture cannot tell Tokyo from UTC")
		}
	})
}

// A re-engagement step for a reader whose devices reported no zone places
// the next step at the sign-up hour, the time of day the network was created;
// one whose device reported a zone places it in that zone at the program's
// hour. The step read the episode row's zone alone, which was empty, and
// placed the reader at 10:00 UTC; then a US purchase's country placed it.
func TestReengagementStepPlacesInTheReadersDay(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		restore := model.Testing_SetReengagementConfig(&model.ReengagementConfig{Enabled: false})
		defer restore()
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		now := server.NowUtc()
		s := model.Reengagement().ScheduleValue()

		open := func(name string, signUp time.Time) server.Id {
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, signUp))
			})
			lastConnect := now.Add(-31 * 24 * time.Hour)
			// the episode keeps a US address's outcomes, which the step's
			// policy reads: with none it is an unknown country's, mailed only
			// with consent evidence
			outcomes, tier := model.MailOutcomesForCountry("US")
			row := &model.NetworkReengagement{
				NetworkId: networkId, Stream: reengagement.StreamLapsed, StartedAt: now.Add(-time.Hour),
				LastConnectAt: &lastConnect, Outcomes: outcomes, PriceTier: tier, NextStep: reengagement.StepR1, NextSendAt: &now,
			}
			if !model.StartNetworkReengagement(ctx, row, now.Add(-time.Duration(s.CooldownDays)*24*time.Hour), now) {
				t.Fatal("episode fixture")
			}
			return networkId
		}
		step := func(networkId server.Id) *ReengagementStepResult {
			result, err := ReengagementStep(&ReengagementStepArgs{NetworkId: networkId, Episode: 1, Step: reengagement.StepR1}, owner)
			if err != nil {
				t.Fatal(err)
			}
			// nothing changed for the network: R1 hands its day to R2
			if result.Action != reengagement.ActionSkip || result.NextStep != reengagement.StepR2 || result.NextSendAt == nil {
				t.Fatalf("R1 %+v", result)
			}
			return result
		}

		// signed up 400 days ago, half a day from now's time of day, so the
		// sign-up hour cannot be the program's hour in UTC by chance
		signUp := now.Add(-400*24*time.Hour + 12*time.Hour).Truncate(time.Minute)
		unknownId := open("synthetic-mail-context-signup-hour", signUp)
		row := model.GetNetworkReengagement(ctx, unknownId)
		reader := reengagementMailReader(ctx, row)
		if reader.TimeZone != "" || reader.TimeZoneSource != reengagement.ContextSourceSignup {
			t.Fatalf("the reader's zone %q from %q, want the sign-up hour", reader.TimeZone, reader.TimeZoneSource)
		}
		if local := signUp.In(reader.SendZone.Loc()); local.Hour() != s.SendHour || local.Minute() != 0 {
			t.Fatalf("the frame places the sign-up at %s, not at the program's hour", local)
		}
		want := reengagement.SendAtZone(row.StartedAt, 0, onboarding.ActivitySendZone(signUp, s.SendHour, 0), s, server.NowUtc())
		if got := *step(unknownId).NextSendAt; got.Sub(want) < -time.Minute || time.Minute < got.Sub(want) {
			t.Errorf("R2 at %s, want %s at the sign-up hour", got, want)
		}

		deviceId := open("synthetic-mail-context-device", signUp)
		if !model.RecordNetworkMailContext(ctx, deviceId, &model.NetworkMailContextReport{TimeZone: "Asia/Tokyo"}, now, onboarding.DefaultMailContextSettings()) {
			t.Fatal("mail context fixture missing")
		}
		tokyo, _ := time.LoadLocation("Asia/Tokyo")
		row = model.GetNetworkReengagement(ctx, deviceId)
		want = reengagement.SendAt(row.StartedAt, 0, tokyo, s, server.NowUtc())
		if got := *step(deviceId).NextSendAt; got.Sub(want) < -time.Minute || time.Minute < got.Sub(want) {
			t.Errorf("R2 at %s, want %s in Tokyo", got, want)
		}
	})
}

// testingReportUtcMailZone records a device zone that keeps UTC all year
// (Atlantic/Reykjavik; a device that reports UTC itself is read as no zone),
// so a campaign test places its sends as in UTC: an onboarding row keeps no
// zone (owner, 2026-12-10).
func testingReportUtcMailZone(t testing.TB, ctx context.Context, networkId server.Id) {
	if !model.RecordNetworkMailContext(ctx, networkId, &model.NetworkMailContextReport{TimeZone: "Atlantic/Reykjavik"}, server.NowUtc(), onboarding.DefaultMailContextSettings()) {
		t.Fatal("the device zone was not recorded")
	}
}
