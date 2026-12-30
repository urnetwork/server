// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"testing"
	"time"
)

// Stream N's default N1 (owner, 2026-11-30): the setup help replaced
// "Should I keep writing to you?" (151 sends, 1 click, none of 22
// reactivated).
func TestNeverActivatedSetupHelp(t *testing.T) {
	s := DefaultSchedule
	f := healthy(StreamNeverActivated)
	f.SetupHelpTemplate = true
	d := Decide(StepN1, f, s)
	if d.Action != ActionSend || d.Template != TemplateN1Nudge || d.Variant != VariantSetupHelp || d.NextStep != "" {
		t.Fatalf("n1 without an answer: %+v, want the setup help as the episode's only email", d)
	}
	// the holdout runs it as a virtual send on the same clock
	f.Holdout = true
	if d := Decide(StepN1, f, s); d.Action != ActionVirtual || d.Variant != VariantSetupHelp {
		t.Errorf("holdout n1: %+v", d)
	}
	f.Holdout = false
	// a first connection still ends the episode first
	f.Reactivated = true
	if d := Decide(StepN1, f, s); d.ExitReason != ExitReactivated {
		t.Errorf("reactivated: %+v", d)
	}
}

// The latched hard-bounce stop ends every N step of both arms without mail;
// no other stream reads it.
func TestNeverActivatedStreamStopped(t *testing.T) {
	s := DefaultSchedule
	for _, holdout := range []bool{false, true} {
		for _, reason := range []string{"", "not_needed", "trust"} {
			f := healthy(StreamNeverActivated)
			f.SetupHelpTemplate = true
			f.Holdout = holdout
			f.OnboardingReason = reason
			f.StreamStopped = true
			for _, step := range []string{StepN1, StepR3} {
				if d := Decide(step, f, s); d.Action != ActionExit || d.ExitReason != ExitStreamStopped {
					t.Errorf("holdout=%t reason %q %s: %+v, want the stop's exit", holdout, reason, step, d)
				}
			}
		}
	}
	lapsed := healthy(StreamLapsed)
	lapsed.StreamStopped = true
	lapsed.Highlights = []string{HighlightConnectionFixes}
	if d := Decide(StepR1, lapsed, s); d.Action != ActionSend {
		t.Errorf("the never-activated stop reaches the lapsed stream: %+v", d)
	}
}

func TestBounceStopTripped(t *testing.T) {
	for _, c := range []struct {
		sent, bounced int
		want          bool
	}{
		{0, 0, false},
		// fewer than 100 sends never stop it
		{99, 99, false},
		{100, 1, false},
		{100, 2, true},
		// 1.5% exactly stops it; just under does not
		{200, 3, true},
		{1000, 14, false},
		{1000, 15, true},
		// N's history: 3 hard bounces in 144 (2.1%)
		{144, 3, true},
	} {
		if got := BounceStopTripped(c.sent, c.bounced); got != c.want {
			t.Errorf("%d bounces of %d sends: %t, want %t", c.bounced, c.sent, got, c.want)
		}
	}
}

func TestBounceStopSince(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	if got := BounceStopSince(now, nil); !got.Equal(now.Add(-30 * 24 * time.Hour)) {
		t.Errorf("without a resume: %s", got)
	}
	resumed := now.Add(-2 * 24 * time.Hour)
	if got := BounceStopSince(now, &resumed); !got.Equal(resumed) {
		t.Errorf("after a resume the window starts at it: %s", got)
	}
	old := now.Add(-40 * 24 * time.Hour)
	if got := BounceStopSince(now, &old); !got.Equal(now.Add(-30 * 24 * time.Hour)) {
		t.Errorf("an old resume: %s", got)
	}
}

func TestStreamStopIds(t *testing.T) {
	if id := StreamStopExperimentId(StreamNeverActivated); id != "stream:never_activated" {
		t.Fatalf("id %q", id)
	}
	if stream, ok := StreamStopStream("stream:never_activated"); !ok || stream != StreamNeverActivated {
		t.Errorf("parse: %q %t", stream, ok)
	}
	for _, id := range []string{"stream:", "stream:nope", "offer_screen_2", "never_activated", ""} {
		if _, ok := StreamStopStream(id); ok {
			t.Errorf("%q is no stream stop", id)
		}
	}
}

func TestConnectionFixesReleasedFor(t *testing.T) {
	day := func(s string) time.Time {
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			panic(err)
		}
		return t
	}
	highlights := []*Highlight{
		{Id: HighlightOutages, Released: map[string]time.Time{"*": day("2026-10-27")}},
		{Id: HighlightConnectionFixes, Released: map[string]time.Time{"windows": day("2026-10-22"), "linux": day("2026-10-22"), "android": day("2026-11-25")}},
	}
	if got := ConnectionFixesReleasedFor(highlights, "android"); got == nil || !got.Equal(day("2026-11-25")) {
		t.Errorf("android: %v", got)
	}
	if got := ConnectionFixesReleasedFor(highlights, "windows"); got == nil || !got.Equal(day("2026-10-22")) {
		t.Errorf("windows: %v", got)
	}
	// the App Store build has no release with the fixes: nothing to update to
	for _, platform := range []string{"ios", "macos", "web", ""} {
		if got := ConnectionFixesReleasedFor(highlights, platform); got != nil {
			t.Errorf("%q: %v, want none", platform, got)
		}
	}
	everywhere := []*Highlight{{Id: HighlightConnectionFixes, Released: map[string]time.Time{"*": day("2026-12-01")}}}
	if got := ConnectionFixesReleasedFor(everywhere, "ios"); got == nil || !got.Equal(day("2026-12-01")) {
		t.Errorf("a release for every platform: %v", got)
	}
	narrowed := []*Highlight{{Id: HighlightConnectionFixes, Platforms: []string{"android"}, Released: map[string]time.Time{"*": day("2026-12-01")}}}
	if got := ConnectionFixesReleasedFor(narrowed, "windows"); got != nil {
		t.Errorf("a platform outside the item's: %v", got)
	}
}

func TestSetupHelpN1Params(t *testing.T) {
	in := ParamsInput{
		Template: TemplateN1Nudge, Variant: VariantSetupHelp, Locale: "en", Location: time.UTC,
		SiteUrl: "https://ur.io/", Token: "T", CompanyLine: "co", DailyDataGb: 30, SetupPlatform: "Android",
	}
	p := BuildParams(in)
	if p["cta_url"] != "https://ur.io/o/connect?t=T" || p["update"] != "" || p["platform"] != "Android" || p["daily_data_gb"] != "30 GiB" || p["company_line"] != "co" || len(p) != 5 {
		t.Errorf("setup help params: %v", p)
	}
	in.SetupUpdate = true
	p = BuildParams(in)
	if p["cta_url"] != "https://ur.io/o/update?t=T" || p["update"] != "1" {
		t.Errorf("setup help update params: %v", p)
	}
	// the token's slug stays connect; the url's /o/update is what the
	// landing page routes by
	if CtaSlug(TemplateN1Nudge, VariantSetupHelp) != "connect" {
		t.Error("setup help slug")
	}
	// the answers' variants are unchanged
	if p := BuildParams(ParamsInput{Template: TemplateN1Nudge, Variant: VariantNotNeeded, SiteUrl: "https://ur.io", Token: "T", DailyDataGb: 30}); p["cta_url"] != "https://ur.io/o/connect?t=T" || p["platform"] != "" || len(p) != 3 {
		t.Errorf("not needed params: %v", p)
	}
}
