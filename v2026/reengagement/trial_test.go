// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

// A trialist whose T1 may go: Pro, inside the trial's day 1 to 2, the
// template uploaded, no recent campaign mail.
func trialFacts(start time.Time, now time.Time) Facts {
	return Facts{
		Stream:         StreamTrial,
		HasEmail:       true,
		NetworkExists:  true,
		ProductUpdates: true,
		Pro:            true,
		Trial: TrialFacts{
			Found:         true,
			StartedAt:     start,
			EndAt:         start.Add(14 * 24 * time.Hour),
			Market:        TrialMarketStripe,
			TemplateReady: true,
			Now:           now,
		},
	}
}

// The scan opens the trials that started on the UTC day before yesterday,
// and the episode's first step goes at the reader's send hour on the scan day
// (SendAtZone(now, 0), as openReengagementEpisode places it). For every start
// in that day and every zone, from UTC-12 to UTC+14, a country's narrowed
// window and an activity frame included, T1 then goes 24 to 72 hours after
// the trial started, inside the reader's window, and DecideTrial sends it.
func TestTrialMailLandsOnTrialDayOneOrTwo(t *testing.T) {
	zones := []onboarding.SendZone{}
	for _, name := range []string{
		"Etc/GMT+12", "Pacific/Pago_Pago", "Pacific/Honolulu", "America/Anchorage", "America/Los_Angeles",
		"America/Denver", "America/Chicago", "America/New_York", "America/Sao_Paulo", "Atlantic/Azores",
		"UTC", "Europe/London", "Europe/Berlin", "Europe/Moscow", "Asia/Tehran", "Asia/Dubai", "Asia/Kolkata",
		"Asia/Kathmandu", "Asia/Jakarta", "Asia/Shanghai", "Asia/Tokyo", "Australia/Sydney", "Pacific/Auckland",
		"Pacific/Chatham", "Pacific/Kiritimati",
	} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("%s: %s", name, err)
		}
		zones = append(zones, onboarding.ZoneSendZone(loc))
	}
	for _, country := range []string{"US", "RU", "BR", "AU", "ID", "JP"} {
		zone, ok := onboarding.CountrySendZone(country)
		if !ok {
			t.Fatalf("country zone %s", country)
		}
		zones = append(zones, zone)
	}
	for _, hour := range []int{0, 6, 12, 18, 23} {
		zones = append(zones, onboarding.ActivitySendZone(time.Date(2026, 12, 3, hour, 0, 0, 0, time.UTC), 15, 0))
	}
	s := DefaultSchedule
	for _, scanDay := range []time.Time{day("2026-12-05"), day("2026-03-29"), day("2026-10-25")} {
		scan := scanDay.Add(2*time.Hour + 30*time.Minute)
		from, to := TrialScanWindow(scan, 0)
		if !from.Equal(scanDay.Add(-48*time.Hour)) || !to.Equal(scanDay.Add(-24*time.Hour)) {
			t.Fatalf("scan %s: window [%s, %s), want the day before yesterday", scan, from, to)
		}
		for start := from; start.Before(to); start = start.Add(15 * time.Minute) {
			for _, zone := range zones {
				at := SendAtZone(scan, 0, zone, s, scan)
				age := at.Sub(start)
				if age < TrialMailFrom || TrialMailBefore <= age {
					t.Fatalf("scan %s, zone %v, trial %s: T1 at %s, %s after the start", scan, zone.Loc(), start, at, age)
				}
				if d := DecideTrial(StepT1, trialFacts(start, at), s); d.Action != ActionSend || d.Template != TemplateT1Pro || d.Variant != VariantDefault || d.NextStep != "" {
					t.Fatalf("scan %s, zone %v, trial %s: %+v", scan, zone.Loc(), start, d)
				}
			}
		}
	}
}

// A missed scan catches up the days before, and their trials are older by
// T1's time: past TrialMailBefore the step ends the episode instead of
// mailing on day three.
func TestTrialMailCatchUpNeverMailsLate(t *testing.T) {
	scanDay := day("2026-12-05")
	scan := scanDay.Add(2*time.Hour + 30*time.Minute)
	from, to := TrialScanWindow(scan, 2*24*time.Hour)
	if !from.Equal(scanDay.Add(-4*24*time.Hour)) || !to.Equal(scanDay.Add(-24*time.Hour)) {
		t.Fatalf("catch-up window [%s, %s)", from, to)
	}
	start := scanDay.Add(-3*24*time.Hour - time.Hour)
	at := scan.Add(10 * time.Hour)
	if d := DecideTrial(StepT1, trialFacts(start, at), DefaultSchedule); d.Action != ActionExit || d.ExitReason != ExitTrialLate {
		t.Fatalf("a trial 3 days old: %+v, want exit %s", d, ExitTrialLate)
	}
	// the same at 71 hours still goes
	if d := DecideTrial(StepT1, trialFacts(start, start.Add(71*time.Hour)), DefaultSchedule); d.Action != ActionSend {
		t.Fatalf("71 hours in: %+v", d)
	}
	if d := DecideTrial(StepT1, trialFacts(start, start.Add(72*time.Hour)), DefaultSchedule); d.ExitReason != ExitTrialLate {
		t.Fatalf("72 hours in: %+v", d)
	}
	if d := DecideTrial(StepT1, trialFacts(start, start.Add(24*time.Hour-time.Second)), DefaultSchedule); d.ExitReason != ExitTrialEarly {
		t.Fatalf("under a day in: %+v", d)
	}
}

// Every exit of stream T, and what does not exit it: Pro and an onboarding
// sequence still running, which end every other stream.
func TestTrialStreamExits(t *testing.T) {
	start := day("2026-12-01").Add(15 * time.Hour)
	now := start.Add(36 * time.Hour)
	cases := []struct {
		name   string
		mutate func(f *Facts)
		want   string
	}{
		{"no email", func(f *Facts) { f.HasEmail = false }, ExitNoEmail},
		{"deleted", func(f *Facts) { f.NetworkExists = false }, ExitNetworkDeleted},
		{"no arm: its experiment stopped", func(f *Facts) { f.Paused = true }, ExitPaused},
		{"product updates off", func(f *Facts) { f.ProductUpdates = false }, ExitOptOut},
		{"suppressed", func(f *Facts) { f.Suppressed = true }, ExitSuppressed},
		{"policy", func(f *Facts) { f.PolicyExit = onboarding.ExitCountryNoMarketing }, onboarding.ExitCountryNoMarketing},
		{"complained", func(f *Facts) { f.Complained = true }, ExitComplained},
		{"bounced", func(f *Facts) { f.Bounced = true }, ExitBounced},
		{"capped", func(f *Facts) { f.SentLastYear = 6 }, ExitCapped},
		{"no template", func(f *Facts) { f.Trial.TemplateReady = false }, ExitTrialNoTemplate},
		{"paid already", func(f *Facts) { f.Trial.Paid = true }, ExitTrialPaid},
		{"Pro ended", func(f *Facts) { f.Pro = false }, ExitTrialNotRunning},
		{"free period over", func(f *Facts) { f.Trial.EndAt = now }, ExitTrialNotRunning},
		{"no trial window", func(f *Facts) { f.Trial.Found = false }, ExitTrialNotRunning},
		{"recent campaign mail", func(f *Facts) { f.Trial.RecentMail = true }, ExitTrialRecentMail},
		{"too early", func(f *Facts) { f.Trial.Now = start.Add(23 * time.Hour) }, ExitTrialEarly},
		{"too late", func(f *Facts) { f.Trial.Now = start.Add(73 * time.Hour) }, ExitTrialLate},
	}
	for _, c := range cases {
		f := trialFacts(start, now)
		c.mutate(&f)
		if d := Decide(StepT1, f, DefaultSchedule); d.Action != ActionExit || d.ExitReason != c.want {
			t.Errorf("%s: %+v, want exit %s", c.name, d, c.want)
		}
	}

	f := trialFacts(start, now)
	f.OnboardingActive = true
	if d := Decide(StepT1, f, DefaultSchedule); d.Action != ActionSend {
		t.Errorf("an onboarding sequence still running: %+v, want send", d)
	}
	f.Holdout = true
	if d := Decide(StepT1, f, DefaultSchedule); d.Action != ActionVirtual || d.Template != TemplateT1Pro {
		t.Errorf("holdout: %+v, want a virtual send", d)
	}
	// any other step in a trial episode ends it
	if d := Decide(StepR3, trialFacts(start, now), DefaultSchedule); d.Action != ActionExit || d.ExitReason != ExitDone {
		t.Errorf("another step: %+v", d)
	}
	// the other streams keep their exits: a Pro network leaves a lapsed episode
	lapsed := healthy(StreamLapsed)
	lapsed.Pro = true
	if d := Decide(StepR2, lapsed, DefaultSchedule); d.ExitReason != ExitPro {
		t.Errorf("lapsed and Pro: %+v", d)
	}
}

// T1's params are exactly its manifest's keys, with the trial's end in the
// reader's language and zone and the Pro cap grouped as the language writes
// numbers; its button opens the app.
func TestTrialParamsMatchManifest(t *testing.T) {
	mmm := filepath.Join("..", "..", "mmm")
	if v := os.Getenv("URNETWORK_MMM_ROOT"); v != "" {
		mmm = v
	}
	path := filepath.Join(mmm, "reengagement", "templates", TemplateT1Pro, VariantDefault, "manifest.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if _, statErr := os.Stat(filepath.Join(mmm, "reengagement", "templates")); statErr != nil {
			t.Skip("mmm/reengagement/templates is not checked out next to server (set URNETWORK_MMM_ROOT)")
		}
		t.Fatal(err)
	}
	var manifest struct {
		Params map[string]string `json:"params"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	now := day("2026-12-03").Add(10 * time.Hour)
	end := day("2026-12-15").Add(3 * time.Hour)
	in := ParamsInput{
		Template: TemplateT1Pro, Variant: VariantDefault, Locale: "en", Location: time.UTC, Now: now,
		SiteUrl: "https://ur.io/", Token: "T", CompanyLine: "co", DailyDataGb: 30,
		TrialEndAt: &end, ProProxies: 1000,
	}
	p := BuildParams(in)
	gotKeys, wantKeys := []string{}, []string{}
	for k := range p {
		gotKeys = append(gotKeys, k)
	}
	for k := range manifest.Params {
		wantKeys = append(wantKeys, k)
	}
	slices.Sort(gotKeys)
	slices.Sort(wantKeys)
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("t1_pro params %v, manifest %v", gotKeys, wantKeys)
	}
	if p["cta_url"] != "https://ur.io/o/connect?t=T" || p["daily_data_gb"] != "30 GiB" || p["trial_end_date"] != "Dec 15" || p["pro_proxies"] != "1,000" || p["company_line"] != "co" {
		t.Fatalf("t1_pro params: %v", p)
	}
	if CtaSlug(TemplateT1Pro, VariantDefault) != onboarding.SlugConnect {
		t.Fatalf("T1's button: %s", CtaSlug(TemplateT1Pro, VariantDefault))
	}
	// German groups with a dot; the date follows the reader's zone: 03:00 UTC
	// on the 15th is the evening of the 14th in Los Angeles
	la, _ := time.LoadLocation("America/Los_Angeles")
	in.Locale, in.Location = "de", la
	p = BuildParams(in)
	if p["pro_proxies"] != "1.000" || p["trial_end_date"] != onboarding.FormatDayLocale(end, la, "de", now) || p["trial_end_date"] == "" {
		t.Fatalf("de params: %v", p)
	}
	if got, want := onboarding.FormatDayLocale(end, la, "en", now), "Dec 14"; got != want {
		t.Fatalf("the end in the reader's zone: %s, want %s", got, want)
	}
	// without a trial window or a cap the lines stay empty, never a zero
	in.TrialEndAt, in.ProProxies = nil, 0
	p = BuildParams(in)
	if p["trial_end_date"] != "" || p["pro_proxies"] != "" {
		t.Fatalf("empty params: %v", p)
	}
}

// The trial windows, as the subscription metrics classify them; the SQL in
// model/reengagement_trial_model.go mirrors this (and its DB test checks
// both agree).
func TestTrialEndClassification(t *testing.T) {
	start := day("2026-12-01")
	d := 24 * time.Hour
	zero, priced := int64(0), int64(39990)
	cases := []struct {
		name  string
		w     TrialRenewalWindow
		trial bool
		end   time.Time
	}{
		{"stripe trial", TrialRenewalWindow{Market: "stripe", StartTime: start, EndTime: start.Add(44 * d), PaidEndTime: start.Add(14 * d)}, true, start.Add(14 * d)},
		{"stripe paid year", TrialRenewalWindow{Market: "stripe", StartTime: start, EndTime: start.Add(395 * d), PaidEndTime: start.Add(365 * d), NetRevenueNanoCents: 39_990_000_000}, false, time.Time{}},
		{"stripe $0 year (a discount to nothing)", TrialRenewalWindow{Market: "stripe", StartTime: start, EndTime: start.Add(395 * d), PaidEndTime: start.Add(365 * d)}, false, time.Time{}},
		{"stripe $0 at 27 days", TrialRenewalWindow{Market: "stripe", StartTime: start, EndTime: start.Add(57 * d), PaidEndTime: start.Add(27 * d)}, false, time.Time{}},
		{"apple trial", TrialRenewalWindow{Market: "apple", StartTime: start, EndTime: start.Add(15 * d), NetRevenueNanoCents: 10_000_000, PriceMilliunits: &zero}, true, start.Add(14 * d)},
		{"apple without a ledger price", TrialRenewalWindow{Market: "apple", StartTime: start, EndTime: start.Add(15 * d), NetRevenueNanoCents: 10_000_000}, false, time.Time{}},
		{"apple paid", TrialRenewalWindow{Market: "apple", StartTime: start, EndTime: start.Add(366 * d), NetRevenueNanoCents: 27_000_000_000, PriceMilliunits: &priced}, false, time.Time{}},
		{"play trial", TrialRenewalWindow{Market: "google", StartTime: start, EndTime: start.Add(15 * d), NetRevenueNanoCents: 3_500_000_000}, true, start.Add(14 * d)},
		{"play days added, 2 days", TrialRenewalWindow{Market: "google", StartTime: start, EndTime: start.Add(3 * d), NetRevenueNanoCents: 3_500_000_000}, true, start.Add(2 * d)},
		{"play under 2 days", TrialRenewalWindow{Market: "google", StartTime: start, EndTime: start.Add(2*d + time.Hour), NetRevenueNanoCents: 3_500_000_000}, false, time.Time{}},
		{"play charged year", TrialRenewalWindow{Market: "google", StartTime: start, EndTime: start.Add(380 * d), NetRevenueNanoCents: 3_500_000_000}, false, time.Time{}},
		{"crypto year", TrialRenewalWindow{Market: "solana", StartTime: start, EndTime: start.Add(395 * d), NetRevenueNanoCents: 39_990_000_000}, false, time.Time{}},
	}
	for _, c := range cases {
		end, trial := TrialWindowEnd(c.w)
		if trial != c.trial || !end.Equal(c.end) {
			t.Errorf("%s: trial %t ends %s, want %t %s", c.name, trial, end, c.trial, c.end)
		}
	}
	if !TrialPaidWindow(cases[1].w) || !TrialPaidWindow(cases[6].w) || !TrialPaidWindow(cases[10].w) {
		t.Error("paid windows")
	}
	if TrialPaidWindow(cases[0].w) || TrialPaidWindow(cases[4].w) || TrialPaidWindow(cases[7].w) || TrialPaidWindow(cases[2].w) {
		t.Error("trials and $0 windows are not paid")
	}
	// a Play window shorter than a paid period is the days Play adds
	if TrialPaidWindow(TrialRenewalWindow{Market: "google", StartTime: start, EndTime: start.Add(time.Hour), NetRevenueNanoCents: 1}) {
		t.Error("the days Play adds are not paid")
	}
}

// The trial stream's flow step is a re-engagement one, and its episodes are
// counted as stream T's.
func TestTrialFlowStep(t *testing.T) {
	if !onboarding.IsReengagementFlowStep(StepT1) || !slices.Contains(onboarding.ReengagementFlowSteps(), StepT1) || onboarding.IsFlowStep(StepT1) {
		t.Fatal("t1 flow step")
	}
	if FirstStepStream(StepT1) != StreamTrial {
		t.Fatal("t1 opens a trial episode")
	}
}
