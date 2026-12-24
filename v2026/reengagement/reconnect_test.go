// SPDX-License-Identifier: MPL-2.0

package reengagement

// The lapsed stream's R3 is the one-tap reconnect email (owner, 2026-11-30:
// "One-tap reconnect email"; campaigns review 2026-11-30 item 9). It replaced
// r3_keep, "Should I keep writing to you?", whose keep click decided nothing
// after the sunset was dropped (2026-11-15).

import (
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

func lapsedAtR3() Facts {
	f := healthy(StreamLapsed)
	f.ReconnectTemplate = true
	return f
}

func TestLapsedR3IsTheOneTapReconnect(t *testing.T) {
	s := DefaultSchedule
	f := lapsedAtR3()
	d := Decide(StepR3, f, s)
	if d.Action != ActionSend || d.Template != TemplateR3Reconnect || d.Variant != VariantLapsed || d.NextStep != "" || d.Suppress != "" || d.Quiet || d.JoinFix != "" {
		t.Fatalf("lapsed r3: %+v, want r3_reconnect/lapsed as the episode's last email", d)
	}
	// news or none, the same email: the flags decide what it shows
	f.Highlights = []string{HighlightConnectionFixes}
	if d := Decide(StepR3, f, s); d.Template != TemplateR3Reconnect || d.Variant != VariantLapsed {
		t.Errorf("lapsed r3 with news: %+v", d)
	}
	// the holdout runs it as a virtual send on the same clock
	hold := lapsedAtR3()
	hold.Holdout = true
	if d := Decide(StepR3, hold, s); d.Action != ActionVirtual || d.Template != TemplateR3Reconnect || d.NextStep != "" {
		t.Errorf("holdout r3: %+v", d)
	}
	// a click or an answer since the episode began: no R3, as before
	clicked := lapsedAtR3()
	clicked.Clicked = true
	if d := Decide(StepR3, clicked, s); d.Action != ActionExit || d.ExitReason != ExitEngaged {
		t.Errorf("clicked: %+v", d)
	}
	answered := lapsedAtR3()
	answered.Reason = ReasonSlow
	if d := Decide(StepR3, answered, s); d.Action != ActionExit || d.ExitReason != ExitEngaged {
		t.Errorf("answered: %+v", d)
	}
	back := lapsedAtR3()
	back.Reactivated = true
	if d := Decide(StepR3, back, s); d.Action != ActionExit || d.ExitReason != ExitReactivated {
		t.Errorf("reactivated: %+v", d)
	}
}

// Until the release uploads r3_reconnect/lapsed and writes its ids, the lapsed
// R3 ends the episode without mail, in both arms. It never falls back to
// r3_keep (the permission ask the owner retired), and it never decides to
// send, which with no template fails the send and retries the step forever.
func TestLapsedR3WithoutItsTemplateEndsWithoutMail(t *testing.T) {
	for _, holdout := range []bool{false, true} {
		f := healthy(StreamLapsed)
		f.Holdout = holdout
		f.Highlights = []string{HighlightOutages}
		d := Decide(StepR3, f, DefaultSchedule)
		if d.Action != ActionExit || d.ExitReason != ExitNoTemplate || d.Template != "" || d.Suppress != "" {
			t.Errorf("holdout=%t: %+v, want exit no_template", holdout, d)
		}
	}
}

// N's R3 (after an N1 that answered an onboarding reason) is not the lapsed
// R3: it stays on r3_keep, template or none.
func TestNeverActivatedR3StaysOnKeep(t *testing.T) {
	f := healthy(StreamNeverActivated)
	f.OnboardingReason = onboarding.ReasonTrust
	for _, present := range []bool{false, true} {
		f.ReconnectTemplate = present
		if d := Decide(StepR3, f, DefaultSchedule); d.Action != ActionSend || d.Template != TemplateR3Keep || d.Variant != VariantDefault {
			t.Errorf("reconnect template %t: n r3 %+v, want r3_keep", present, d)
		}
	}
}

func TestReconnectSlug(t *testing.T) {
	if ReconnectSlug(false) != onboarding.SlugConnect || ReconnectSlug(true) != onboarding.SlugUpdate {
		t.Errorf("slugs: %q %q", ReconnectSlug(false), ReconnectSlug(true))
	}
	if CtaSlug(TemplateR3Reconnect, VariantLapsed) != onboarding.SlugConnect {
		t.Errorf("default slug %q", CtaSlug(TemplateR3Reconnect, VariantLapsed))
	}
	for _, slug := range []string{ReconnectSlug(false), ReconnectSlug(true)} {
		if !onboarding.IsLandingSlug(slug) {
			t.Errorf("%q is not a landing slug", slug)
		}
	}
}

func TestAppVersionDate(t *testing.T) {
	for _, c := range []struct {
		version string
		want    string
	}{
		{"2026.10.15-1072765730", "2026-10-15"},
		{"2026.8.17", "2026-08-17"},
		{"v2026.11.22", "2026-11-22"},
		{" 2026.11.22+build ", "2026-11-22"},
		{"", ""},
		{"1.2", ""},
		{"2026.10", ""},
		{"2026.x.1", ""},
		{"2026.2.30", ""},
		{"2026.13.1", ""},
	} {
		got, ok := AppVersionDate(c.version)
		if c.want == "" {
			if ok {
				t.Errorf("%q: %s, want no date", c.version, got)
			}
			continue
		}
		if !ok || got.Format("2006-01-02") != c.want {
			t.Errorf("%q: %s %t, want %s", c.version, got, ok, c.want)
		}
	}
}

// The button opens the new version only when a change the email names
// reached the reader's platform after the day their app's version names.
func TestReconnectUpdateRule(t *testing.T) {
	date := func(s string) time.Time {
		v, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	highlights := []*Highlight{
		{Id: HighlightConnectionFixes, Released: map[string]time.Time{"android": date("2026-11-25"), "windows": date("2026-10-22")}},
		{Id: HighlightOutages, Released: map[string]time.Time{"*": date("2026-10-27")}},
		{Id: HighlightPostQuantum, Released: map[string]time.Time{"*": date("2026-11-19")}},
	}
	fixes := []string{HighlightConnectionFixes}
	for _, c := range []struct {
		name     string
		applied  []string
		platform string
		version  string
		want     bool
	}{
		{"older app, fix named", fixes, "android", "2026.10.15-1073121200", true},
		{"the day before the release", fixes, "android", "2026.11.24", true},
		{"built on the release day", fixes, "android", "2026.11.25-1", false},
		{"newer app", fixes, "android", "2026.11.28-1111074470", false},
		{"unknown version", fixes, "android", "", false},
		{"unreadable version", fixes, "android", "nightly", false},
		{"no news", nil, "android", "2026.10.15", false},
		{"another platform's date", fixes, "windows", "2026.10.30", false},
		{"no date for the platform", fixes, "ios", "2026.8.17", false},
		{"every platform at once", []string{HighlightPostQuantum}, "ios", "2026.8.17", true},
		{"news about the service needs no update", []string{HighlightOutages}, "linux", "2026.10.22", false},
		{"news and a fix: the fix decides", []string{HighlightOutages, HighlightConnectionFixes}, "android", "2026.10.15", true},
		{"an id the config doesn't have", []string{HighlightConnectionRegion}, "android", "2026.10.15", false},
	} {
		if got := ReconnectUpdate(highlights, c.applied, c.platform, c.version); got != c.want {
			t.Errorf("%s: %t, want %t", c.name, got, c.want)
		}
	}
}

func TestReconnectParams(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	last := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	in := ParamsInput{
		Template: TemplateR3Reconnect, Variant: VariantLapsed, Locale: "en", Location: time.UTC, Now: now,
		SiteUrl: "https://ur.io/", Token: "T", CompanyLine: "co", DailyDataGb: 30, LastConnectAt: &last,
		Highlights: []string{HighlightConnectionFixes, HighlightOutages},
	}
	p := BuildParams(in)
	want := map[string]string{
		"cta_url":              "https://ur.io/o/connect?t=T",
		"update":               "",
		"last_connect_date":    "Oct 5",
		"daily_data_gb":        "30 GiB",
		"hl_connection_fixes":  "1",
		"hl_connection_region": "",
		"hl_post_quantum":      "",
		"hl_outages":           "1",
		"hl_any":               "1",
		"reason_url_1":         "https://ur.io/f/T?why=stopped",
		"reason_url_2":         "https://ur.io/f/T?why=slow",
		"reason_url_3":         "https://ur.io/f/T?why=not_needed",
		"reason_url_4":         "https://ur.io/f/T?why=switched",
		"reason_url_5":         "https://ur.io/f/T?why=other",
		"company_line":         "co",
	}
	if len(p) != len(want) {
		t.Errorf("params %v, want exactly %v", p, want)
	}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("%s = %q, want %q", k, p[k], v)
		}
	}
	// out of date: the update button, on the same token
	in.ReconnectUpdate = true
	p = BuildParams(in)
	if p["cta_url"] != "https://ur.io/o/update?t=T" || p["update"] != "1" || p["reason_url_3"] != "https://ur.io/f/T?why=not_needed" {
		t.Errorf("update params: %v", p)
	}
	// no news: no flags, no line introducing them
	in.Highlights = nil
	p = BuildParams(in)
	if p["hl_any"] != "" || p["hl_outages"] != "" || p["hl_connection_fixes"] != "" {
		t.Errorf("no news: %v", p)
	}
}

// The five reasons are R2's, in R2's order, and the feedback route records
// each from an R3 token: it records an R2 reason from any re-engagement flow
// step's token (controller OnboardingFeedbackToken), and r3 is one.
func TestReconnectReasonsAreR2s(t *testing.T) {
	if !onboarding.IsReengagementFlowStep(StepR3) {
		t.Fatal("r3 must be a re-engagement flow step for its reason links to record")
	}
	p := BuildParams(ParamsInput{Template: TemplateR3Reconnect, Variant: VariantLapsed, SiteUrl: "https://ur.io", Token: "T", Now: time.Now()})
	got := []string{}
	for i := range R2Reasons {
		got = append(got, p["reason_url_"+string(rune('1'+i))])
	}
	want := []string{}
	for _, reason := range R2Reasons {
		if !IsR2Reason(reason) {
			t.Errorf("%s is not an R2 reason", reason)
		}
		want = append(want, onboarding.FeedbackUrl("https://ur.io", "T", "why="+reason))
	}
	if !slices.Equal(got, want) {
		t.Errorf("reason links %v, want %v", got, want)
	}
}
