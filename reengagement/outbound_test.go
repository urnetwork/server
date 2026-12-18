// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/onboarding"
)

// every version of a template live, or none
func outboundVersions(template string, state OutboundStepState) map[string]OutboundStepState {
	versions := map[string]OutboundStepState{}
	for _, variant := range OutboundTemplateVariants(template) {
		versions[variant] = state
	}
	return versions
}

var outboundLive = OutboundStepState{On: true, Confirmed: true, TemplateReady: true}

// a mailable reader with no team, every version of the step's template live
func outboundFacts(step string) Facts {
	return Facts{
		Stream:         StreamOutbound,
		HasEmail:       true,
		NetworkExists:  true,
		ProductUpdates: true,
		Outbound: OutboundFacts{
			Settings:             DefaultOutboundSettings(),
			Versions:             outboundVersions(OutboundStepTemplate(step), outboundLive),
			TeamKnown:            true,
			ReplyComplaintsKnown: true,
			Released:             true,
		},
	}
}

// Every known answer picks its follow-up. No answer picks the general one.
func TestOutboundAnswerPicksItsFollowUp(t *testing.T) {
	want := map[string]string{
		AnswerMachines: VariantOps,
		AnswerDomain:   VariantDev,
		AnswerAgents:   VariantProduct,
		AnswerFiles:    VariantGeneral,
		AnswerSecurity: VariantSecurity,
		AnswerOther:    VariantGeneral,
		AnswerBill:     VariantGeneral,
		AnswerLabs:     VariantLabs,
		"":             VariantGeneral,
		"stopped":      VariantGeneral,
	}
	for answer, variant := range want {
		if got := OutboundFollowUp(answer); got != variant {
			t.Errorf("answer %q picks %q, want %q", answer, got, variant)
		}
	}
	if len(OutboundAnswers()) != 8 {
		t.Fatalf("answers: %v", OutboundAnswers())
	}
	for _, answer := range OutboundAnswers() {
		if !IsOutboundAnswer(answer) || !slices.Contains(OutboundTemplateVariants(TemplateTeamFollow), OutboundFollowUp(answer)) {
			t.Errorf("answer %q", answer)
		}
	}
	for _, answer := range []string{"", "stopped", "Agents", "agents "} {
		if IsOutboundAnswer(answer) {
			t.Errorf("%q is no answer", answer)
		}
	}
}

// The stream's steps are short flow steps the token knows, re-engagement
// positions and never onboarding's, each with its campaign and template.
func TestOutboundFlowStepsTheTokenKnows(t *testing.T) {
	steps := []string{StepTeamLaunch, StepTeamFollow, StepTeamReply, StepRelaunchBurner, StepRelaunchBot}
	if !slices.Equal(steps, onboarding.OutboundFlowSteps()) {
		t.Fatalf("steps %v, the token's %v", steps, onboarding.OutboundFlowSteps())
	}
	for _, step := range steps {
		if !onboarding.IsTokenFlowStep(step) || !onboarding.IsReengagementFlowStep(step) || !onboarding.IsOutboundFlowStep(step) || onboarding.IsFlowStep(step) {
			t.Errorf("%s: the token's vocabulary", step)
		}
		if !slices.Contains(onboarding.ReengagementFlowSteps(), step) {
			t.Errorf("%s: not among the re-engagement steps", step)
		}
		if OutboundStepCampaign(step) == "" || OutboundStepTemplate(step) == "" || !IsOutboundTemplate(OutboundStepTemplate(step)) {
			t.Errorf("%s: campaign %q template %q", step, OutboundStepCampaign(step), OutboundStepTemplate(step))
		}
		if 4 < len(step) {
			t.Errorf("%s is no short flow step", step)
		}
	}
	for _, step := range []string{StepR1, StepT1, onboarding.StepE1} {
		if onboarding.IsOutboundFlowStep(step) || OutboundStepCampaign(step) != "" {
			t.Errorf("%s is not the stream's", step)
		}
	}
	claims := &onboarding.TokenClaims{NetworkId: [16]byte{1}, Step: onboarding.SlugFeedback, FlowStep: StepTeamLaunch, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	token, err := onboarding.SignToken([]byte("synthetic-key"), claims)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := onboarding.ParseToken([][]byte{[]byte("synthetic-key")}, token, time.Now())
	if err != nil || parsed.FlowStep != StepTeamLaunch {
		t.Fatal("a tm1 token does not round-trip", parsed, err)
	}
}

// team_1_launch goes to a reader with no team, in the default version; a
// reader with a team gets none, a store that cannot answer retries the step,
// and a holdout network's launch is a virtual send on the same schedule.
func TestOutboundTeamLaunchGoesToReadersWithNoTeam(t *testing.T) {
	s := DefaultSchedule
	f := outboundFacts(StepTeamLaunch)
	d := Decide(StepTeamLaunch, f, s)
	if d.Action != ActionSend || d.Template != TemplateTeamLaunch || d.Variant != VariantDefault || d.NextStep != StepTeamFollow || d.NextDay != 7 {
		t.Fatalf("launch: %+v", d)
	}
	f.Outbound.HasTeam = true
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionExit || d.ExitReason != ExitHasTeam {
		t.Errorf("a reader with a team: %+v", d)
	}
	f = outboundFacts(StepTeamLaunch)
	f.Outbound.TeamKnown = false
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionRetry || d.NextStep != StepTeamLaunch {
		t.Errorf("a store that cannot answer: %+v", d)
	}
	f = outboundFacts(StepTeamLaunch)
	f.Holdout = true
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionVirtual || d.Template != TemplateTeamLaunch || d.NextStep != StepTeamFollow || d.NextDay != 7 {
		t.Errorf("holdout: %+v", d)
	}
}

// team_2_follow goes 7 days in, in the version the answer picked, to readers
// with no team; the reply goes 14 days after the launch. A version that is
// not live gives way to the general one, as the product manifest asks.
func TestOutboundFollowUpIsTheAnswersVersion(t *testing.T) {
	s := DefaultSchedule
	for answer, variant := range map[string]string{AnswerAgents: VariantProduct, AnswerMachines: VariantOps, AnswerDomain: VariantDev, AnswerSecurity: VariantSecurity, AnswerFiles: VariantGeneral, "": VariantGeneral} {
		f := outboundFacts(StepTeamFollow)
		f.Outbound.Answer = answer
		d := Decide(StepTeamFollow, f, s)
		if d.Action != ActionSend || d.Template != TemplateTeamFollow || d.Variant != variant || d.NextStep != StepTeamReply || d.NextDay != 14 {
			t.Errorf("answer %q: %+v, want %s", answer, d, variant)
		}
	}
	f := outboundFacts(StepTeamFollow)
	f.Outbound.Answer = AnswerAgents
	f.Outbound.Versions[VariantProduct] = OutboundStepState{On: true}
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionSend || d.Variant != VariantGeneral || d.UnconfirmedVariant != VariantProduct {
		t.Errorf("product unconfirmed: %+v", d)
	}
	f.Outbound.Versions[VariantProduct] = OutboundStepState{}
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionSend || d.Variant != VariantGeneral || d.UnconfirmedVariant != "" {
		t.Errorf("product off: %+v", d)
	}
	f.Outbound.Versions = outboundVersions(TemplateTeamFollow, OutboundStepState{})
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionSkip || d.NextStep != StepTeamReply || d.NextDay != 14 {
		t.Errorf("follow-up off: %+v", d)
	}
	f = outboundFacts(StepTeamFollow)
	f.Outbound.HasTeam = true
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionExit || d.ExitReason != ExitHasTeam {
		t.Errorf("a team by day 7: %+v", d)
	}
	f = outboundFacts(StepTeamFollow)
	f.Holdout = true
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionVirtual || d.Variant != VariantGeneral || d.NextDay != 14 {
		t.Errorf("holdout follow-up: %+v", d)
	}
}

// A version switched on without a person's confirmation of its needs sends
// nothing and says what it would have sent; a switch that is off sends
// nothing. The campaign's first step ends the episode then, a later one is
// passed.
func TestOutboundUnconfirmedSwitchSendsNothing(t *testing.T) {
	s := DefaultSchedule
	f := outboundFacts(StepTeamLaunch)
	f.Outbound.Versions = outboundVersions(TemplateTeamLaunch, OutboundStepState{On: true, TemplateReady: true})
	d := Decide(StepTeamLaunch, f, s)
	if d.Action != ActionExit || d.ExitReason != ExitStepUnconfirmed || d.UnconfirmedVariant != VariantDefault {
		t.Errorf("unconfirmed launch: %+v", d)
	}
	f.Holdout = true
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionExit || d.ExitReason != ExitStepUnconfirmed {
		t.Errorf("unconfirmed launch, holdout: %+v", d)
	}
	f = outboundFacts(StepTeamLaunch)
	f.Outbound.Versions = outboundVersions(TemplateTeamLaunch, OutboundStepState{Confirmed: true, TemplateReady: true})
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionExit || d.ExitReason != ExitStepOff || d.UnconfirmedVariant != "" {
		t.Errorf("launch off: %+v", d)
	}
	f = outboundFacts(StepTeamLaunch)
	f.Outbound.Versions = outboundVersions(TemplateTeamLaunch, OutboundStepState{On: true, Confirmed: true})
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionExit || d.ExitReason != ExitStepOff {
		t.Errorf("launch with no template: %+v", d)
	}
	f = outboundFacts(StepTeamFollow)
	f.Outbound.Versions = outboundVersions(TemplateTeamFollow, OutboundStepState{On: true, TemplateReady: true})
	if d := Decide(StepTeamFollow, f, s); d.Action != ActionSkip || d.UnconfirmedVariant != VariantGeneral || d.NextStep != StepTeamReply {
		t.Errorf("unconfirmed follow-up: %+v", d)
	}
	f = outboundFacts(StepRelaunchBot)
	f.Outbound.Versions = outboundVersions(TemplateRelaunchBot, OutboundStepState{On: true, TemplateReady: true})
	if d := Decide(StepRelaunchBot, f, s); d.Action != ActionSkip || d.UnconfirmedVariant != VariantLapsed || d.NextStep != "" {
		t.Errorf("unconfirmed bot: %+v", d)
	}
}

// team_3_reply goes only to a reader who tapped an answer and has no team,
// and only while team_2_follow's complaints stay under its line; counts that
// cannot be read hold it.
func TestOutboundReplyGoesOnlyUnderItsLine(t *testing.T) {
	s := DefaultSchedule
	f := outboundFacts(StepTeamReply)
	if d := Decide(StepTeamReply, f, s); d.Action != ActionExit || d.ExitReason != ExitNoAnswer {
		t.Errorf("no answer: %+v", d)
	}
	f.Outbound.Answer = AnswerAgents
	d := Decide(StepTeamReply, f, s)
	if d.Action != ActionSend || d.Template != TemplateTeamReply || d.Variant != VariantDefault || d.NextStep != "" {
		t.Errorf("reply: %+v", d)
	}
	f.Outbound.ReplyComplaintsOver = true
	if d := Decide(StepTeamReply, f, s); d.Action != ActionExit || d.ExitReason != ExitReplyComplaints {
		t.Errorf("past the line: %+v", d)
	}
	f.Outbound.ReplyComplaintsKnown = false
	f.Outbound.ReplyComplaintsOver = false
	if d := Decide(StepTeamReply, f, s); d.Action != ActionRetry {
		t.Errorf("unread counts: %+v", d)
	}
	f = outboundFacts(StepTeamReply)
	f.Outbound.Answer = AnswerOther
	f.Outbound.HasTeam = true
	if d := Decide(StepTeamReply, f, s); d.Action != ActionExit || d.ExitReason != ExitHasTeam {
		t.Errorf("a team by day 14: %+v", d)
	}
}

// relaunch_1_burner goes once Burner reached the reader's platform, Bot 7
// days later once Bot has; each waits for its release, then gives up.
func TestOutboundRelaunchWaitsForItsRelease(t *testing.T) {
	s := DefaultSchedule
	f := outboundFacts(StepRelaunchBurner)
	d := Decide(StepRelaunchBurner, f, s)
	if d.Action != ActionSend || d.Template != TemplateRelaunchBurner || d.Variant != VariantLapsed || d.NextStep != StepRelaunchBot || d.NextDay != 7 {
		t.Fatalf("burner: %+v", d)
	}
	f.Outbound.Released = false
	if d := Decide(StepRelaunchBurner, f, s); d.Action != ActionRetry {
		t.Errorf("burner not released: %+v", d)
	}
	f.Outbound.ReleaseWaitOver = true
	if d := Decide(StepRelaunchBurner, f, s); d.Action != ActionExit || d.ExitReason != ExitNotReleased {
		t.Errorf("burner never released: %+v", d)
	}
	f = outboundFacts(StepRelaunchBot)
	if d := Decide(StepRelaunchBot, f, s); d.Action != ActionSend || d.Template != TemplateRelaunchBot || d.NextStep != "" {
		t.Errorf("bot: %+v", d)
	}
	// the relaunch reads no team
	f.Outbound.TeamKnown = false
	if d := Decide(StepRelaunchBot, f, s); d.Action != ActionSend {
		t.Errorf("bot without a team store: %+v", d)
	}
	f.Holdout = true
	if d := Decide(StepRelaunchBot, f, s); d.Action != ActionVirtual {
		t.Errorf("bot holdout: %+v", d)
	}
}

// The house rules end an outbound episode as they end every other one, but
// Pro does not: Pro readers are in the Team audience, and the relaunch is a
// reason to stay on Pro. The yearly cap holds.
func TestOutboundGlobalExitsKeepPro(t *testing.T) {
	s := DefaultSchedule
	f := outboundFacts(StepTeamLaunch)
	f.Pro = true
	if d := Decide(StepTeamLaunch, f, s); d.Action != ActionSend {
		t.Errorf("pro: %+v", d)
	}
	for _, c := range []struct {
		mutate func(f *Facts)
		want   string
	}{
		{func(f *Facts) { f.HasEmail = false }, ExitNoEmail},
		{func(f *Facts) { f.ProductUpdates = false }, ExitOptOut},
		{func(f *Facts) { f.Suppressed = true }, ExitSuppressed},
		{func(f *Facts) { f.PolicyExit = onboarding.ExitConsentEvidence }, onboarding.ExitConsentEvidence},
		{func(f *Facts) { f.Complained = true }, ExitComplained},
		{func(f *Facts) { f.Bounced = true }, ExitBounced},
		{func(f *Facts) { f.OnboardingActive = true }, ExitOnboardingActive},
		{func(f *Facts) { f.SentLastYear = 6 }, ExitCapped},
	} {
		for _, step := range onboarding.OutboundFlowSteps() {
			f := outboundFacts(step)
			f.Outbound.Answer = AnswerAgents
			c.mutate(&f)
			if d := Decide(step, f, s); d.Action != ActionExit || d.ExitReason != c.want {
				t.Errorf("%s: %+v, want %s", step, d, c.want)
			}
		}
	}
}

// Q-OB-3's audience: a desktop or CLI client, an address at a company domain
// (outside the consumer providers', subdomains included), or Pro. A gmail.com
// reader with none of the others is not in it.
func TestOutboundTeamAudience(t *testing.T) {
	consumer := DefaultOutboundConsumerDomains()
	for _, c := range []struct {
		email   string
		company bool
	}{
		{"reader@gmail.com", false},
		{"Reader@GMAIL.COM", false},
		{"reader@googlemail.com", false},
		{"reader@mail.yahoo.com", false},
		{"reader@proton.me", false},
		{"reader@privaterelay.appleid.com", false},
		{"reader@company.example", true},
		{"reader@eng.company.example", true},
		{"reader@notgmail.com", true},
		{"no-at-sign", false},
		{"reader@", false},
	} {
		if got := CompanyAddress(c.email, consumer); got != c.company {
			t.Errorf("%s: company %t, want %t", c.email, got, c.company)
		}
	}
	if OutboundAtWork(false, "reader@gmail.com", false, consumer) {
		t.Error("a gmail.com reader with no desktop, no CLI and no Pro is in the Team audience")
	}
	if !OutboundAtWork(true, "reader@gmail.com", false, consumer) || !OutboundAtWork(false, "reader@gmail.com", true, consumer) || !OutboundAtWork(false, "reader@company.example", false, consumer) {
		t.Error("a desktop, Pro or a company domain each make a reader at work")
	}
	if !GmailAddress("reader@gmail.com", DefaultOutboundSettings().GmailDomains) || GmailAddress("reader@company.example", DefaultOutboundSettings().GmailDomains) {
		t.Error("gmail addresses")
	}
	cli := DefaultOutboundSettings().CliDeviceSpecs
	if !CliDeviceSpec("ur", cli) || !CliDeviceSpec(" UR-bridge ", cli) || CliDeviceSpec("ur enclave", cli) || CliDeviceSpec("", cli) {
		t.Error("cli device specs")
	}
	for platform, desktop := range map[string]bool{"macos": true, "windows": true, "linux": true, "ios": false, "android": false, "web": false, "": false} {
		if DesktopPlatform(platform) != desktop {
			t.Errorf("platform %q", platform)
		}
	}
}

// The relaunch's waves by lapse: under 12 months, 12 to 24, over 24; a
// reader is lapsed after 31 days without a connection, or with none on
// record.
func TestOutboundLapseBands(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 30, 0, 0, time.UTC)
	months := DefaultOutboundRelaunchSettings().BandMonths
	for _, c := range []struct {
		at   time.Time
		band int
	}{
		{now.AddDate(0, 0, -40), 0},
		{now.AddDate(0, -11, -29), 0},
		{now.AddDate(0, -12, 0), 1},
		{now.AddDate(0, -23, 0), 1},
		{now.AddDate(0, -24, 0), 2},
		{now.AddDate(-5, 0, 0), 2},
	} {
		if got := OutboundLapseBand(c.at, now, months); got != c.band {
			t.Errorf("%s: band %d, want %d", c.at.Format(time.DateOnly), got, c.band)
		}
	}
	recent, lapsed := now.AddDate(0, 0, -30), now.AddDate(0, 0, -31)
	if OutboundLapsed(&recent, now, 31) || !OutboundLapsed(&lapsed, now, 31) || !OutboundLapsed(nil, now, 31) {
		t.Error("lapsed at 31 days")
	}
}

// A complaint rate passes a line when it is over it, from the least sends on:
// 1 spam report in 1,250 sends is the house line of 0.08% itself, 2 pass it.
func TestOutboundComplaintsPassLine(t *testing.T) {
	for _, c := range []struct {
		sends, complaints int
		line              float64
		minSends          int
		want              bool
	}{
		{1250, 1, 0.0008, 100, false},
		{1250, 2, 0.0008, 100, true},
		{99, 5, 0.0008, 100, false},
		{1000, 0, 0.0008, 100, false},
		{1000, 1, 0.0004, 1, true},
		{10, 1, 0, 1, true},
		{0, 0, 0.0004, 1, false},
	} {
		if got := OutboundComplaintsPassLine(c.sends, c.complaints, c.line, c.minSends); got != c.want {
			t.Errorf("%d of %d at %g (min %d): %t", c.complaints, c.sends, c.line, c.minSends, got)
		}
	}
}

// The defaults are the plan's: Team's 10% holdout and 0.08% stop line, the
// relaunch's 20% and 0.1%, the reply's line half the stop line, the steps 7
// and 14 days in, lapse at 31 days in bands at 12 and 24 months, the Gmail
// limit under 5,000, and the cooldown waiver off until the owner turns it on.
func TestDefaultOutboundSettings(t *testing.T) {
	s := DefaultOutboundSettings()
	if s.Team.MinHoldoutPercent != 10 || s.Relaunch.MinHoldoutPercent != 20 {
		t.Error("holdouts", s.Team.MinHoldoutPercent, s.Relaunch.MinHoldoutPercent)
	}
	if s.Team.StopLine != 0.0008 || s.Relaunch.StopLine != 0.001 || s.Team.ReplyComplaintLine != s.Team.StopLine/2 {
		t.Error("lines", s.Team.StopLine, s.Relaunch.StopLine, s.Team.ReplyComplaintLine)
	}
	if s.Team.FollowAfterDays != 7 || s.Team.ReplyAfterDays != 14 || s.Relaunch.BotAfterDays != 7 || s.Relaunch.LapsedDays != 31 || !slices.Equal(s.Relaunch.BandMonths, []int{12, 24}) {
		t.Error("days", s.Team, s.Relaunch)
	}
	if s.GmailDailyLimit <= 0 || 5000 <= s.GmailDailyLimit || s.Relaunch.WaiveCooldown || s.Relaunch.LegacyReaders {
		t.Error("gmail limit or waiver", s.GmailDailyLimit, s.Relaunch.WaiveCooldown)
	}
	s.ConsumerDomains[0] = "changed.example"
	if DefaultOutboundSettings().ConsumerDomains[0] == "changed.example" {
		t.Error("the defaults share a list")
	}
	if OutboundStepDay(StepTeamFollow, s) != 7 || OutboundStepDay(StepTeamReply, s) != 14 || OutboundStepDay(StepRelaunchBot, s) != 7 || OutboundStepDay(StepTeamLaunch, s) != 0 {
		t.Error("step days")
	}
}

// A release reaches a platform on its date; "*" covers every platform
// without its own, and an unknown platform only through "*".
func TestOutboundReleased(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	past, future := now.AddDate(0, 0, -1), now.AddDate(0, 0, 1)
	released := map[string]time.Time{"ios": past, "android": future}
	if !OutboundReleased(released, "ios", now) || OutboundReleased(released, "android", now) || OutboundReleased(released, "macos", now) || OutboundReleased(released, "", now) {
		t.Error("per platform")
	}
	released["*"] = past
	if !OutboundReleased(released, "macos", now) || !OutboundReleased(released, "", now) || OutboundReleased(released, "android", now) {
		t.Error("with *")
	}
}

// A wave's tag names its campaign and the UTC day it opened.
func TestOutboundWaveTag(t *testing.T) {
	at := time.Date(2026, 12, 15, 23, 59, 0, 0, time.FixedZone("x", -5*60*60))
	if tag := OutboundWaveTag(OutboundCampaignTeam, at); tag != "outbound_team_20261216" {
		t.Errorf("tag %q", tag)
	}
}

// A step that could not read a fact backs off from its least wait, doubling
// to a day, and lands inside the send window.
func TestRetryAt(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	zone := onboarding.ZoneSendZone(time.UTC)
	if at := RetryAt(0, time.Hour, zone, DefaultSchedule, now); !at.Equal(now.Add(time.Hour)) {
		t.Errorf("first retry %s", at)
	}
	if at := RetryAt(3, 0, zone, DefaultSchedule, now); !at.Equal(now.Add(8 * time.Minute)) {
		t.Errorf("fourth retry %s", at)
	}
	late := time.Date(2026, 12, 15, 19, 30, 0, 0, time.UTC)
	if at := RetryAt(0, time.Hour, zone, DefaultSchedule, late); at.Hour() != 9 || at.Day() != 16 {
		t.Errorf("a retry after the window closes waits for its opening: %s", at)
	}
}

// Each outbound template's params are exactly its manifest's keys
// (mmm/outbound/templates), and the links are the answer page's and the
// landing pages'.
func TestOutboundParamsMatchManifests(t *testing.T) {
	base := ParamsInput{Locale: "en", Location: time.UTC, Now: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), SiteUrl: "https://ur.io/", Token: "T", CompanyLine: "co"}
	p := BuildParams(withTemplate(base, TemplateTeamLaunch, VariantDefault))
	if p["job_url_agents"] != "https://ur.io/f/T?job=agents" || p["job_url_machines"] != "https://ur.io/f/T?job=machines" || p["company_line"] != "co" {
		t.Errorf("launch params %v", p)
	}
	for variant, slug := range map[string]string{VariantLabs: "labs", VariantDev: "cli", VariantSecurity: "learn", VariantOps: "team", VariantProduct: "team", VariantGeneral: "team"} {
		p := BuildParams(withTemplate(base, TemplateTeamFollow, variant))
		if p["cta_url"] != "https://ur.io/o/"+slug+"?t=T" {
			t.Errorf("%s cta %q", variant, p["cta_url"])
		}
	}
	if p := BuildParams(withTemplate(base, TemplateTeamFollow, VariantOps)); p["services_url"] != "https://ur.io/services?type=team&t=T" {
		t.Errorf("ops services %q", p["services_url"])
	}
	if p := BuildParams(withTemplate(base, TemplateRelaunchBot, VariantLapsed)); p["cta_url"] != "https://ur.io/o/bot?t=T" {
		t.Errorf("bot cta %q", p["cta_url"])
	}

	mmm := filepath.Join("..", "..", "mmm")
	if v := os.Getenv("URNETWORK_MMM_ROOT"); v != "" {
		mmm = v
	}
	root := filepath.Join(mmm, "outbound", "templates")
	if _, err := os.Stat(root); err != nil {
		t.Skip("mmm/outbound/templates is not checked out next to server (set URNETWORK_MMM_ROOT)")
	}
	// This is the same catalog the standalone React page imports. Verify
	// both launch versions against the server's current and historic labels.
	catalog, err := os.ReadFile(filepath.Join(mmm, "ur.io", "react", "src", "pages", "standalone", "teamAnswerCopy.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pages map[string]struct {
		Current map[string]string `json:"current"`
		Legacy  map[string]string `json:"legacy"`
	}
	if err := json.Unmarshal(catalog, &pages); err != nil {
		t.Fatal(err)
	}
	for locale, page := range pages {
		for version, labels := range map[string]map[string]string{"": page.Legacy, onboarding.TeamAnswerVersion: page.Current} {
			if len(labels) != len(LaunchAnswers(version)) {
				t.Errorf("unexpected choices for %s %s", locale, version)
			}
			for _, answer := range LaunchAnswers(version) {
				if labels[answer] == "" || (locale == "en" && labels[answer] != OutboundAnswerWords(version, answer)) {
					t.Errorf("incorrect label %s %s %s", locale, version, answer)
				}
			}
		}
	}
	for _, template := range []string{TemplateTeamLaunch, TemplateTeamFollow, TemplateTeamReply, TemplateRelaunchBurner, TemplateRelaunchBot} {
		for _, variant := range OutboundTemplateVariants(template) {
			data, err := os.ReadFile(filepath.Join(root, template, variant, "manifest.json"))
			if err != nil {
				t.Errorf("%s/%s: %s", template, variant, err)
				continue
			}
			var manifest struct {
				Step    string            `json:"step"`
				Variant string            `json:"variant"`
				Params  map[string]string `json:"params"`
			}
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
			if manifest.Step != template || manifest.Variant != variant {
				t.Errorf("%s/%s names %s/%s", template, variant, manifest.Step, manifest.Variant)
			}
			got := BuildParams(withTemplate(base, template, variant))
			var gotKeys, wantKeys []string
			for k := range got {
				gotKeys = append(gotKeys, k)
			}
			for k := range manifest.Params {
				wantKeys = append(wantKeys, k)
			}
			slices.Sort(gotKeys)
			slices.Sort(wantKeys)
			if !slices.Equal(gotKeys, wantKeys) {
				t.Errorf("%s/%s params %v, manifest %v", template, variant, gotKeys, wantKeys)
			}
			for key, value := range got {
				if strings.HasPrefix(key, "job_url_") && !strings.Contains(manifest.Params[key], "?job="+strings.TrimPrefix(key, "job_url_")) {
					t.Errorf("%s: %q, manifest %q", key, value, manifest.Params[key])
				}
			}
		}
	}
	// every version on disk is one the stream knows
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		variants, err := os.ReadDir(filepath.Join(root, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, variant := range variants {
			if !slices.Contains(OutboundTemplateVariants(entry.Name()), variant.Name()) {
				t.Errorf("mmm/outbound/templates/%s/%s is no version of the stream", entry.Name(), variant.Name())
			}
		}
	}
}

func withTemplate(in ParamsInput, template string, variant string) ParamsInput {
	in.Template, in.Variant = template, variant
	return in
}

// Check both complete choice sets. The stored union is never the set of
// choices a single reader is offered.
func TestOutboundLaunchVersions(t *testing.T) {
	if !slices.Equal(LaunchAnswers(""), []string{"machines", "domain", "agents", "files", "security", "other"}) ||
		!slices.Equal(LaunchAnswers(onboarding.TeamAnswerVersion), []string{"bill", "agents", "domain", "machines", "security", "labs", "other"}) ||
		LaunchAnswers("invalid") != nil {
		t.Fatal("answer contract drift")
	}
	for _, answer := range LaunchAnswers(onboarding.TeamAnswerVersion) {
		words := OutboundAnswerWords(onboarding.TeamAnswerVersion, answer)
		message := NewOutboundCallMessage(onboarding.TeamAnswerVersion, answer)
		if words == "" || !strings.Contains(message.Text, words) || !strings.Contains(message.Html, words) {
			t.Errorf("message for %s: %+v", answer, message)
		}
	}
	for _, step := range []string{StepTeamFollow, StepTeamReply} {
		facts := outboundFacts(step)
		facts.Outbound.Answer = AnswerLabs
		if d := Decide(step, facts, DefaultSchedule); d.Action != ActionSend || d.Variant != VariantLabs {
			t.Errorf("%s with human mailbox: %+v", step, d)
		}
		delete(facts.Outbound.Versions, VariantLabs)
		if d := Decide(step, facts, DefaultSchedule); d.Action != ActionSkip {
			t.Errorf("%s without human mailbox: %+v", step, d)
		}
	}
}
