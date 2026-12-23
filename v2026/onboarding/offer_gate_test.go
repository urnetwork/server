// SPDX-License-Identifier: MPL-2.0

package onboarding

import (
	"testing"
	"time"
)

// The offer gate (owner, 2026-11-30; campaigns review item 4): 58% of the
// offer emails went to networks that had never connected, and those 6,007
// sends in five days brought 2 purchases. The offer emails now go only to a
// network that has connected; a never-connected network on path B gets the
// setup help on day 7, unless the never-connected test put it in its control
// arm, which keeps today's offer emails.

func neverConnected(path string, arm string) Facts {
	f := healthy(path)
	f.NeverConnectedArm = arm
	if arm != "" {
		f.NeverConnectedExperiment = "offer_never_connected_1"
	}
	f.SetupHelpTemplate = true
	return f
}

// E3a, the in-app offer's last day, goes only to a network that has
// connected: on path A no arm keeps it, and it never waits for an offer's
// last day for a network that never connected.
func TestOfferGateE3aNeedsAConnection(t *testing.T) {
	lastChance := time.Date(2026, 11, 16, 15, 0, 0, 0, time.UTC)
	for _, arm := range []string{"", NeverConnectedArmControl, NeverConnectedArmSetupHelp} {
		f := neverConnected(PathA, arm)
		f.OfferState = OfferStateActive
		f.OfferEndsSoon = true
		if d := Decide(StepE3, f); d.Action != ActionSkip || d.NextStep != StepE4 || d.NeverConnectedExposure {
			t.Errorf("e3a, never connected, arm %q: %+v, want a skip", arm, d)
		}
		f.OfferEndsSoon = false
		f.LastChanceAt = &lastChance
		if d := Decide(StepE3, f); d.Action != ActionSkip {
			t.Errorf("e3a, never connected, arm %q, the offer's last day ahead: %+v, want a skip and no deferral", arm, d)
		}
		f.HasConnected = true
		if d := Decide(StepE3, f); d.Action != ActionDefer || !d.At.Equal(lastChance) {
			t.Errorf("e3a, connected, arm %q, the offer's last day ahead: %+v, want the deferral", arm, d)
		}
		f.OfferEndsSoon = true
		f.LastChanceAt = nil
		if d := Decide(StepE3, f); d.Action != ActionSend || d.Template != TemplateE3LastChance {
			t.Errorf("e3a, connected, arm %q: %+v, want the last chance", arm, d)
		}
	}
}

// Day 7 on path B for a network that never connected: the setup help and no
// offer, with no test running or in the setup_help arm; today's E4b in the
// control arm. Every one with an assignment is exposed, whatever it is sent.
func TestOfferGateDay7(t *testing.T) {
	setupHelp := func(d Decision) bool {
		return d.Action == ActionSend && d.Template == TemplateE4bSetupHelp && d.Variant == VariantDefault && !d.IssueOffer && d.NextStep == ""
	}
	// day 7 is the last step since the trimmed sequence (E5b is dropped)
	offer := func(d Decision) bool {
		return d.Action == ActionSend && d.Template == TemplateE4bOffer && d.IssueOffer && d.NextStep == ""
	}
	quiet := func(d Decision) bool {
		return d.Action == ActionSkip && !d.IssueOffer && d.NextStep == ""
	}
	for _, c := range []struct {
		name     string
		facts    func() Facts
		want     func(Decision) bool
		wantName string
		exposed  bool
	}{
		{"no test", func() Facts { return neverConnected(PathB, "") }, setupHelp, "setup help", false},
		{"no test, an empty path", func() Facts { return neverConnected("", "") }, setupHelp, "setup help", false},
		{"no test, no template yet", func() Facts {
			f := neverConnected(PathB, "")
			f.SetupHelpTemplate = false
			return f
		}, quiet, "a skip with no offer", false},
		{"setup_help arm", func() Facts { return neverConnected(PathB, NeverConnectedArmSetupHelp) }, setupHelp, "setup help", true},
		{"setup_help arm, no template yet", func() Facts {
			f := neverConnected(PathB, NeverConnectedArmSetupHelp)
			f.SetupHelpTemplate = false
			return f
		}, quiet, "a skip with no offer", true},
		{"setup_help arm where no offer may be emailed", func() Facts {
			f := neverConnected(PathB, NeverConnectedArmSetupHelp)
			f.NoOfferEmail = true
			return f
		}, setupHelp, "setup help (it is no offer)", true},
		{"control arm", func() Facts { return neverConnected(PathB, NeverConnectedArmControl) }, offer, "today's E4b", true},
		{"control arm where no offer may be emailed", func() Facts {
			f := neverConnected(PathB, NeverConnectedArmControl)
			f.NoOfferEmail = true
			return f
		}, quiet, "today's skip", true},
		{"control arm with an offer already", func() Facts {
			f := neverConnected(PathB, NeverConnectedArmControl)
			f.OfferState = OfferStateExpired
			return f
		}, quiet, "today's skip", true},
		{"connected, no test", func() Facts {
			f := neverConnected(PathB, "")
			f.HasConnected = true
			return f
		}, offer, "today's E4b", false},
		{"connected, setup_help arm", func() Facts {
			f := neverConnected(PathB, NeverConnectedArmSetupHelp)
			f.HasConnected = true
			return f
		}, offer, "today's E4b (the test covers networks that never connected)", false},
	} {
		d := Decide(StepE4, c.facts())
		if !c.want(d) {
			t.Errorf("%s: %+v, want %s", c.name, d, c.wantName)
		}
		if d.NeverConnectedExposure != c.exposed {
			t.Errorf("%s: exposure %t, want %t", c.name, d.NeverConnectedExposure, c.exposed)
		}
	}
}

// E5b, the emailed offer's last day, is dropped in the trimmed sequence (owner
// 2026-12-21): no arm gets it, connected or not, and a row still waiting on e5
// ends as done.
func TestOfferGateE5b(t *testing.T) {
	for _, c := range []struct {
		arm       string
		connected bool
	}{
		{"", false},
		{NeverConnectedArmSetupHelp, false},
		{NeverConnectedArmControl, false},
		{"", true},
		{NeverConnectedArmSetupHelp, true},
	} {
		f := neverConnected(PathB, c.arm)
		f.HasConnected = c.connected
		f.OfferState = OfferStateActive
		f.OfferEndsSoon = true
		d := Decide(StepE5, f)
		if d.Action != ActionExit || d.ExitReason != ExitDone {
			t.Errorf("e5b, arm %q, connected %t: %+v, want done", c.arm, c.connected, d)
		}
		if d.NeverConnectedExposure {
			t.Errorf("e5b, arm %q: exposure is day 7's alone", c.arm)
		}
	}
}

// The exposure is day 7 on path B alone: path A's day 7 sends the setup help
// to a never-connected network outside the test, and an exiting network is
// exposed nowhere.
func TestOfferGateExposureIsPathBDay7(t *testing.T) {
	f := neverConnected(PathA, NeverConnectedArmSetupHelp)
	for _, step := range []string{StepE1, StepE2, StepE3, StepE4} {
		if d := Decide(step, f); d.NeverConnectedExposure {
			t.Errorf("path A %s: %+v", step, d)
		}
	}
	// path A's control arm gets the setup help too: the test's arms are path
	// B's
	f = neverConnected(PathA, NeverConnectedArmControl)
	if d := Decide(StepE4, f); d.Action != ActionSend || d.Template != TemplateE4bSetupHelp || d.IssueOffer || d.NeverConnectedExposure {
		t.Errorf("path A day 7 in the control arm: %+v", d)
	}
	f = neverConnected(PathB, NeverConnectedArmControl)
	f.ProductUpdates = false
	if d := Decide(StepE4, f); d.Action != ActionExit || d.NeverConnectedExposure {
		t.Errorf("an exit at day 7: %+v", d)
	}
}

func TestAppUpdateDue(t *testing.T) {
	released := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		version string
		want    bool
	}{
		// Google Play's 2026.10.15 lacks the fixes
		{"2026.10.15-1073121200", true},
		{"v2026.9.3", true},
		{"2026.11.17", true},
		// the release itself, built three days before it went live
		{"2026.11.22", false},
		{"2026.11.18-1084000000", false},
		{"2026.11.28", false},
		// unknown versions are never out of date
		{"", false},
		{"nightly", false},
		{"2026.11", false},
		{"2026.2.30", false},
		{"2026.13.1", false},
	} {
		if got := AppUpdateDue(c.version, &released); got != c.want {
			t.Errorf("version %q against a release on %s: %t, want %t", c.version, released.Format("2006-01-02"), got, c.want)
		}
	}
	if AppUpdateDue("2026.8.17", nil) {
		t.Error("a platform without the release has no update to get")
	}
}

func TestSetupHelpParams(t *testing.T) {
	in := ParamsInput{
		Template: TemplateE4bSetupHelp, Variant: VariantDefault, Platform: "Android", DailyDataGb: 30,
		Token: "T", SiteUrl: "https://ur.io/", CompanyLine: "co",
	}
	p := BuildParams(in)
	if p["cta_url"] != "https://ur.io/o/connect?t=T" || p["update"] != "" || p["platform"] != "Android" || p["daily_data_gb"] != "30 GiB" || p["company_line"] != "co" {
		t.Errorf("connect params: %v", p)
	}
	in.Update = true
	p = BuildParams(in)
	if p["cta_url"] != "https://ur.io/o/update?t=T" || p["update"] != "1" {
		t.Errorf("update params: %v", p)
	}
	// and the not-activated feedback email's four one-tap reasons, since the
	// trimmed sequence (TestSetupHelpReasonLinks)
	if len(p) != 9 || p["reason_url_2"] != "https://ur.io/f/T?why=not_working" {
		t.Errorf("params %v, want cta_url, daily_data_gb, platform, update, reason_url_1..4 and company_line", p)
	}
	// the token carries the template, which the landing reads as connect;
	// the update button's url names /o/update, which the page routes by
	if LandingSlug(TemplateE4bSetupHelp) != SlugConnect {
		t.Errorf("slug %q", LandingSlug(TemplateE4bSetupHelp))
	}
	if SetupHelpCtaUrl("https://ur.io", "T", true) != "https://ur.io/o/update?t=T" {
		t.Error("the shared button url")
	}
}
