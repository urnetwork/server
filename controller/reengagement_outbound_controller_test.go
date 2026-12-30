// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
)

// outboundFixture runs the outbound stream against the private store, with a
// Brevo stand-in that records sends and answers the complaint counts it is
// given, and a team store the test fills.
type outboundFixture struct {
	t     testing.TB
	ctx   context.Context
	owner *session.ClientSession
	cfg   *model.ReengagementConfig

	stateLock sync.Mutex
	sends     []map[string]any
	// tag -> Brevo's counts
	stats map[string]outboundTagStats
	// the statistics endpoint answers 503
	statsUnavailable bool
	teams            map[server.Id]bool
}

const (
	outboundTestTeamExperiment     = "outbound_team_test"
	outboundTestRelaunchExperiment = "outbound_relaunch_test"
)

func outboundTestExperiment(id string, holdout float64) *model.OnboardingExperiment {
	return &model.OnboardingExperiment{
		Id:         id,
		Surface:    model.ExperimentSurfaceReengagementOutbound,
		Status:     model.ExperimentStatusRunning,
		Start:      "2026-11-01",
		Allocation: map[string]float64{"control": 100 - holdout, model.ExperimentVariantHoldout: holdout},
		Variants:   map[string]map[string]any{"control": {}, model.ExperimentVariantHoldout: {}},
	}
}

// outboundTestConfig turns on the stream with every version of the named
// templates live (switched on, confirmed, uploaded), each campaign under its
// experiment, Burner and Bot released everywhere.
func outboundTestConfig(templates ...string) *model.ReengagementConfig {
	steps := map[string]map[string]*model.ReengagementOutboundStepConfig{}
	ids := map[string]map[string]map[string]int{}
	id := 500
	for _, template := range templates {
		steps[template] = map[string]*model.ReengagementOutboundStepConfig{}
		ids[template] = map[string]map[string]int{}
		for _, variant := range reengagement.OutboundTemplateVariants(template) {
			steps[template][variant] = &model.ReengagementOutboundStepConfig{
				On: true, ConfirmedBy: "owner-test", ConfirmedAt: "2026-11-01",
				Released: map[string]string{"*": "2026-11-01"},
			}
			id++
			ids[template][variant] = map[string]int{"en": id}
		}
	}
	return &model.ReengagementConfig{
		Enabled: true,
		Streams: model.ReengagementStreamsConfig{Outbound: true},
		Experiments: []*model.OnboardingExperiment{
			outboundTestExperiment(outboundTestTeamExperiment, 10),
			outboundTestExperiment(outboundTestRelaunchExperiment, 20),
		},
		Outbound: model.ReengagementOutboundConfig{
			Brevo:    model.OnboardingBrevoConfig{Templates: ids},
			Steps:    steps,
			Team:     model.ReengagementOutboundCampaignConfig{Experiment: outboundTestTeamExperiment},
			Relaunch: model.ReengagementOutboundCampaignConfig{Experiment: outboundTestRelaunchExperiment},
		},
	}
}

func outboundTeamTemplates() []string {
	return []string{reengagement.TemplateTeamLaunch, reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply}
}

func outboundRelaunchTemplates() []string {
	return []string{reengagement.TemplateRelaunchBurner, reengagement.TemplateRelaunchBot}
}

func newOutboundFixture(t testing.TB, cfg *model.ReengagementConfig) *outboundFixture {
	ctx := t.Context()
	self := &outboundFixture{
		t:     t,
		ctx:   ctx,
		owner: session.NewLocalClientSession(ctx, "", nil),
		stats: map[string]outboundTagStats{},
		teams: map[server.Id]bool{},
	}
	restoreReengagement := model.Testing_SetReengagementConfig(cfg)
	self.cfg = model.Reengagement()
	restoreOnboarding := model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	outboundComplaints.clear()
	// a Brevo stand-in on the test's own vault, whose signing key the
	// landing tokens need
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/smtp/email"):
			body, _ := io.ReadAll(r.Body)
			var send map[string]any
			_ = json.Unmarshal(body, &send)
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				self.sends = append(self.sends, send)
			}()
			_, _ = w.Write([]byte(`{"messageId":"<synthetic-` + server.NewId().String() + `@smtp.example>"}`))
		case strings.HasSuffix(r.URL.Path, "/smtp/statistics/aggregatedReport"):
			stats, unavailable := func() (outboundTagStats, bool) {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				return self.stats[r.URL.Query().Get("tag")], self.statsUnavailable
			}()
			if unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"synthetic_unavailable"}`))
				return
			}
			body, _ := json.Marshal(stats)
			_, _ = w.Write(body)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	previousBaseUrl, previousApiKey, previousTeam := brevoApiBaseUrl, brevoApiKey, outboundNetworkHasTeam
	brevoApiBaseUrl = testServer.URL + "/v3"
	brevoApiKey = func() string { return "synthetic-brevo-key" }
	outboundNetworkHasTeam = func(ctx context.Context, networkId server.Id) (bool, bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.teams[networkId], true
	}
	t.Cleanup(func() {
		testServer.Close()
		brevoApiBaseUrl, brevoApiKey, outboundNetworkHasTeam = previousBaseUrl, previousApiKey, previousTeam
		model.SetPausedVariantsForTest(nil)
		outboundComplaints.clear()
		restoreOnboarding()
		restoreReengagement()
		self.owner.Cancel()
	})
	return self
}

func (self *outboundFixture) setTeam(networkId server.Id, hasTeam bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.teams[networkId] = hasTeam
}

func (self *outboundFixture) setStats(tag string, stats outboundTagStats) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.stats[tag] = stats
	outboundComplaints.clear()
}

func (self *outboundFixture) setStatsUnavailable(unavailable bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statsUnavailable = unavailable
	outboundComplaints.clear()
}

// A mailed wave of the campaign on `day`: one episode started in its
// control arm.
func (self *outboundFixture) wave(campaign string, experimentId string, day time.Time, now time.Time) {
	server.Raise(model.AddOnboardingEvent(self.ctx, &model.OnboardingEvent{NetworkId: server.NewId(), Name: model.EventReengageEpisodeStarted, At: day, ReceivedAt: now,
		Props: map[string]any{"stream": "outbound", "campaign": campaign, "experiment": experimentId, "arm": "control"}}))
}

// The judgment the last scan in this process published for a campaign:
// stopped, complaints unread, and when.
func outboundJudgment(campaign string) (stopped float64, complaintsUnread float64, judgedAt time.Time) {
	return testutil.ToFloat64(reengagementOutboundStopped.WithLabelValues(campaign)),
		testutil.ToFloat64(reengagementOutboundComplaintsUnread.WithLabelValues(campaign)),
		time.Unix(int64(testutil.ToFloat64(reengagementOutboundJudgedTimestamp.WithLabelValues(campaign))), 0).UTC()
}

func requireOutboundJudgment(t testing.TB, campaign string, wantStopped float64, wantComplaintsUnread float64, wantJudgedAt time.Time) {
	t.Helper()
	stopped, complaintsUnread, judgedAt := outboundJudgment(campaign)
	if stopped != wantStopped || complaintsUnread != wantComplaintsUnread || !judgedAt.Equal(wantJudgedAt.Truncate(time.Second)) {
		t.Fatalf("%s judged stopped=%v complaints_unread=%v at %s, want stopped=%v complaints_unread=%v at %s",
			campaign, stopped, complaintsUnread, judgedAt, wantStopped, wantComplaintsUnread, wantJudgedAt)
	}
}

// sendsTo is the Brevo sends to a network's admin.
func (self *outboundFixture) sendsTo(networkId server.Id) []map[string]any {
	_, userAuth, _ := model.GetNetworkAdminUserAuth(self.ctx, networkId)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	out := []map[string]any{}
	for _, send := range self.sends {
		to, _ := send["to"].([]any)
		for _, address := range to {
			if m, _ := address.(map[string]any); m != nil && m["email"] == userAuth {
				out = append(out, send)
			}
		}
	}
	return out
}

// reader makes a network in the campaign experiment's arm, at `email` ("" for
// the fixture's company address), with consent evidence and product updates
// on.
func (self *outboundFixture) reader(name string, experimentId string, arm string, email string) server.Id {
	var experiment *model.OnboardingExperiment
	for _, e := range self.cfg.Experiments {
		if e.Id == experimentId {
			experiment = e
		}
	}
	networkId := server.NewId()
	for experiment.Assign(networkId) != arm {
		networkId = server.NewId()
	}
	userId := server.NewId()
	model.Testing_CreateNetwork(self.ctx, networkId, "synthetic-outbound-"+name+"-"+networkId.String(), userId)
	server.Tx(self.ctx, func(tx server.PgTx) {
		if email != "" {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_user SET user_auth = $2 WHERE user_id = $1`, userId, strings.ReplaceAll(email, "{id}", networkId.String())))
		}
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO account_preferences (network_id, product_updates, product_updates_source) VALUES ($1, true, $2)`, networkId, onboarding.ConsentSourceSignupSwitch))
	})
	return networkId
}

func (self *outboundFixture) device(networkId server.Id, spec string) {
	model.Testing_CreateDevice(self.ctx, networkId, server.NewId(), server.NewId(), "synthetic device", spec)
}

func (self *outboundFixture) scan(now time.Time) *ReengagementScanResult {
	result, err := reengagementScanAt(&ReengagementScanArgs{}, self.owner, now)
	if err != nil {
		self.t.Fatal("scan", err)
	}
	return result
}

// step runs the network's next step at `at`.
func (self *outboundFixture) step(networkId server.Id, at time.Time) *ReengagementStepResult {
	row := model.GetNetworkReengagement(self.ctx, networkId)
	if row == nil || row.Exited() {
		self.t.Fatalf("network %s has no open episode: %+v", networkId, row)
	}
	result, err := reengagementStepAt(&ReengagementStepArgs{NetworkId: networkId, Episode: row.Episode, Step: row.NextStep}, self.owner, at)
	if err != nil {
		self.t.Fatalf("step %s of %s: %s", row.NextStep, networkId, err)
	}
	return result
}

func (self *outboundFixture) row(networkId server.Id) *model.NetworkReengagement {
	return model.GetNetworkReengagement(self.ctx, networkId)
}

func outboundParam(send map[string]any, name string) string {
	params, _ := send["params"].(map[string]any)
	v, _ := params[name].(string)
	return v
}

func outboundTags(send map[string]any) []string {
	out := []string{}
	list, _ := send["tags"].([]any)
	for _, tag := range list {
		out = append(out, fmt.Sprint(tag))
	}
	return out
}

// An eligible reader at work gets team_1_launch, its answer links opening
// the answer page, and 7 days later the follow-up its answer picked; a
// reader with a team gets none, and one who makes a team after the launch
// gets no follow-up.
func TestOutboundTeamLaunchThenTheFollowUpItsAnswerPicked(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		atWork := f.reader("at-work", outboundTestTeamExperiment, "control", "")
		withTeam := f.reader("with-team", outboundTestTeamExperiment, "control", "")
		f.setTeam(withTeam, true)
		laterTeam := f.reader("later-team", outboundTestTeamExperiment, "control", "")

		result := f.scan(now)
		if result.Opened["outbound.team"] != 2 {
			t.Fatalf("opened %v, candidates %v", result.Opened, result.Candidates)
		}
		if row := f.row(withTeam); row != nil {
			t.Fatalf("a reader with a team got an episode: %+v", row)
		}
		row := f.row(atWork)
		if row == nil || row.Stream != reengagement.StreamOutbound || row.NextStep != reengagement.StepTeamLaunch || row.ExperimentId != outboundTestTeamExperiment || row.Variant != "control" {
			t.Fatalf("episode %+v", row)
		}
		starts := model.ListNetworkReengagementEpisodeStarts(f.ctx, atWork, 10)
		if len(starts) != 1 || starts[0].Campaign != reengagement.OutboundCampaignTeam || !starts[0].At.Equal(now) {
			t.Errorf("episode start %+v", starts)
		}

		launchAt := *row.NextSendAt
		launch := f.step(atWork, launchAt)
		if launch.Action != reengagement.ActionSend || launch.Template != reengagement.TemplateTeamLaunch || launch.Variant != reengagement.VariantDefault || launch.NextStep != reengagement.StepTeamFollow {
			t.Fatalf("launch %+v", launch)
		}
		sends := f.sendsTo(atWork)
		if len(sends) != 1 {
			t.Fatalf("launch sends %d", len(sends))
		}
		if url := outboundParam(sends[0], "job_url_agents"); !strings.Contains(url, "/f/") || !strings.HasSuffix(url, "?job=agents") {
			t.Errorf("answer link %q", url)
		}
		if !slices.Contains(outboundTags(sends[0]), reengagement.OutboundWaveTag(reengagement.OutboundCampaignTeam, now)) {
			t.Errorf("tags %v carry no wave", outboundTags(sends[0]))
		}
		if emails := model.ListNetworkReengagementEmails(f.ctx, atWork); len(emails) != 1 || emails[0].Template != reengagement.TemplateTeamLaunch {
			t.Errorf("recorded sends %+v", emails)
		}
		if day := launch.NextSendAt.Sub(row.StartedAt); day < 6*24*time.Hour || 8*24*time.Hour < day {
			t.Errorf("the follow-up is placed %s after the start", day)
		}
		// opening a link saves nothing; a press does (outbound-answer-links)
		if !model.SetNetworkOutboundAnswer(f.ctx, atWork, reengagement.AnswerAgents, launchAt.Add(time.Hour)) {
			t.Fatal("the answer was not saved")
		}
		follow := f.step(atWork, launchAt.Add(7*24*time.Hour+time.Hour))
		if follow.Action != reengagement.ActionSend || follow.Template != reengagement.TemplateTeamFollow || follow.Variant != reengagement.VariantProduct || follow.NextStep != reengagement.StepTeamReply {
			t.Fatalf("follow-up %+v", follow)
		}
		if sends := f.sendsTo(atWork); len(sends) != 2 || !strings.Contains(outboundParam(sends[1], "cta_url"), "/o/team?t=") {
			t.Errorf("follow-up sends %d", len(sends))
		}

		// a team made after the launch: no follow-up
		laterRow := f.row(laterTeam)
		if f.step(laterTeam, *laterRow.NextSendAt).Action != reengagement.ActionSend {
			t.Fatal("launch to the later team")
		}
		f.setTeam(laterTeam, true)
		if r := f.step(laterTeam, laterRow.NextSendAt.Add(7*24*time.Hour+time.Hour)); r.Action != reengagement.ActionExit || r.ExitReason != reengagement.ExitHasTeam {
			t.Errorf("follow-up to a reader with a team now: %+v", r)
		}
		if sends := f.sendsTo(laterTeam); len(sends) != 1 {
			t.Errorf("later team sends %d", len(sends))
		}
		if len(f.sendsTo(withTeam)) != 0 {
			t.Error("a reader with a team was mailed")
		}
		// each campaign goes to a reader once
		if again := f.scan(now.Add(24 * time.Hour)); again.Opened["outbound.team"] != 0 {
			t.Errorf("opened again %v", again.Opened)
		}
	})
}

// A holdout network's episode runs as virtual sends on the mailed arm's
// days: nothing reaches Brevo.
func TestOutboundHoldoutGetsVirtualSendsOnTheSameDays(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		mailed := f.reader("mailed", outboundTestTeamExperiment, "control", "")
		holdout := f.reader("holdout", outboundTestTeamExperiment, model.ExperimentVariantHoldout, "")
		f.scan(now)
		mailedRow, holdoutRow := f.row(mailed), f.row(holdout)
		if holdoutRow == nil || holdoutRow.Variant != model.ExperimentVariantHoldout || !holdoutRow.NextSendAt.Equal(*mailedRow.NextSendAt) {
			t.Fatalf("holdout episode %+v, mailed %+v", holdoutRow, mailedRow)
		}
		launchAt := *mailedRow.NextSendAt
		mailedLaunch, holdoutLaunch := f.step(mailed, launchAt), f.step(holdout, launchAt)
		if mailedLaunch.Action != reengagement.ActionSend || holdoutLaunch.Action != reengagement.ActionVirtual || holdoutLaunch.Template != reengagement.TemplateTeamLaunch {
			t.Fatalf("launch: mailed %+v, holdout %+v", mailedLaunch, holdoutLaunch)
		}
		if !holdoutLaunch.NextSendAt.Equal(*mailedLaunch.NextSendAt) {
			t.Errorf("the follow-ups fall on other days: holdout %s, mailed %s", holdoutLaunch.NextSendAt, mailedLaunch.NextSendAt)
		}
		if model.CountOnboardingEvents(f.ctx, holdout, model.EventReengageVirtualSend) != 1 {
			t.Error("no virtual send recorded")
		}
		if follow := f.step(holdout, launchAt.Add(7*24*time.Hour+time.Hour)); follow.Action != reengagement.ActionVirtual || follow.Variant != reengagement.VariantGeneral {
			t.Errorf("holdout follow-up %+v", follow)
		}
		if reply := f.step(holdout, launchAt.Add(14*24*time.Hour+time.Hour)); reply.Action != reengagement.ActionExit || reply.ExitReason != reengagement.ExitNoAnswer {
			t.Errorf("holdout reply %+v", reply)
		}
		if len(f.sendsTo(holdout)) != 0 {
			t.Error("the holdout was mailed")
		}
	})
}

// The scan leaves out a network in another running experiment's holdout, in
// an open episode, or in a running onboarding sequence.
func TestOutboundLeavesOutOtherHoldoutsOpenEpisodesAndOnboarding(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		cfg := outboundTestConfig(outboundTeamTemplates()...)
		cfg.Experiments = append(cfg.Experiments, &model.OnboardingExperiment{
			Id: "reengage_lapsed_test", Surface: model.ExperimentSurfaceReengagementLapsed, Status: model.ExperimentStatusRunning, Start: "2026-11-01",
			Allocation: map[string]float64{"control": 50, model.ExperimentVariantHoldout: 50},
			Variants:   map[string]map[string]any{"control": {}, model.ExperimentVariantHoldout: {}},
		})
		f := newOutboundFixture(t, cfg)
		now := outboundTestScanTime()
		heldOut := f.reader("held-out", outboundTestTeamExperiment, "control", "")
		server.Raise(model.AddOnboardingEvent(f.ctx, &model.OnboardingEvent{NetworkId: heldOut, Name: model.EventReengageEpisodeStarted, At: now.Add(-90 * 24 * time.Hour), ReceivedAt: now,
			Props: map[string]any{"stream": "lapsed", "experiment": "reengage_lapsed_test", "arm": model.ExperimentVariantHoldout}}))
		inEpisode := f.reader("in-episode", outboundTestTeamExperiment, "control", "")
		if !model.StartNetworkReengagement(f.ctx, &model.NetworkReengagement{NetworkId: inEpisode, Stream: reengagement.StreamLapsed, StartedAt: now, NextStep: reengagement.StepR2}, now, now) {
			t.Fatal("open episode")
		}
		inOnboarding := f.reader("in-onboarding", outboundTestTeamExperiment, "control", "")
		nextAt := now.Add(24 * time.Hour)
		if !model.CreateNetworkOnboarding(f.ctx, &model.NetworkOnboarding{NetworkId: inOnboarding, CreatedAt: now.Add(-2 * 24 * time.Hour), Email: true, NextStep: onboarding.StepE2, NextSendAt: &nextAt}) {
			t.Fatal("onboarding row")
		}
		eligible := f.reader("eligible", outboundTestTeamExperiment, "control", "")

		result := f.scan(now)
		if result.Opened["outbound.team"] != 1 {
			t.Fatalf("opened %v", result.Opened)
		}
		if row := f.row(eligible); row == nil || row.Stream != reengagement.StreamOutbound {
			t.Errorf("the eligible reader: %+v", row)
		}
		for name, networkId := range map[string]server.Id{"held out": heldOut, "in an episode": inEpisode, "in onboarding": inOnboarding} {
			if row := f.row(networkId); row != nil && row.Stream == reengagement.StreamOutbound {
				t.Errorf("a network %s got an outbound episode", name)
			}
		}
	})
}

// One campaign email a week across every program: an outbound step within 7
// days of an onboarding or a re-engagement email defers, and an onboarding
// step within 7 days of an outbound email defers.
func TestOutboundSevenDayCapAcrossEveryProgram(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		afterOnboarding := f.reader("after-onboarding", outboundTestTeamExperiment, "control", "")
		afterReengagement := f.reader("after-reengagement", outboundTestTeamExperiment, "control", "")
		f.scan(now)
		stepAt := now.Add(time.Hour)
		sentAt := stepAt.Add(-3 * 24 * time.Hour)
		server.Tx(f.ctx, func(tx server.PgTx) {
			model.AddNetworkOnboardingEmailInTx(tx, f.ctx, &model.NetworkOnboardingEmail{MessageId: "<synthetic-" + server.NewId().String() + "@smtp.example>",
				NetworkId: afterOnboarding, Step: onboarding.StepE5, Template: onboarding.TemplateE4Feedback, Variant: onboarding.VariantDefault, SentAt: sentAt})
			model.AddNetworkReengagementEmailInTx(tx, f.ctx, &model.NetworkReengagementEmail{MessageId: "<synthetic-" + server.NewId().String() + "@smtp.example>",
				NetworkId: afterReengagement, Step: reengagement.StepT1, Template: reengagement.TemplateT1Pro, Variant: reengagement.VariantDefault, SentAt: sentAt})
		})
		for name, networkId := range map[string]server.Id{"onboarding": afterOnboarding, "re-engagement": afterReengagement} {
			r := f.step(networkId, stepAt)
			if r.Action != reengagement.ActionSkip || r.NextStep != reengagement.StepTeamLaunch || r.Deferrals != 1 || r.NextSendAt == nil || r.NextSendAt.Before(sentAt.Add(7*24*time.Hour)) {
				t.Errorf("after a %s email: %+v", name, r)
			}
			if len(f.sendsTo(networkId)) != 0 {
				t.Errorf("after a %s email, mailed", name)
			}
		}

		// the onboarding sequence defers within 7 days of an outbound email
		enroll := func() server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(f.ctx, networkId, "synthetic-outbound-onboarding-"+networkId.String(), server.NewId())
			if !model.CreateNetworkOnboarding(f.ctx, &model.NetworkOnboarding{NetworkId: networkId, CreatedAt: now.Add(-time.Hour), Path: onboarding.PathB,
				Email: true, Platform: "android", NextStep: onboarding.StepE1, NextSendAt: &now}) {
				t.Fatal("onboarding row")
			}
			return networkId
		}
		afterOutbound, control := enroll(), enroll()
		server.Tx(f.ctx, func(tx server.PgTx) {
			model.AddNetworkReengagementEmailInTx(tx, f.ctx, &model.NetworkReengagementEmail{MessageId: "<synthetic-" + server.NewId().String() + "@smtp.example>",
				NetworkId: afterOutbound, Step: reengagement.StepTeamLaunch, Template: reengagement.TemplateTeamLaunch, Variant: reengagement.VariantDefault, SentAt: now.Add(-3 * 24 * time.Hour)})
		})
		// E1's template, which the sequence's dry run renders
		restore := model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Brevo: model.OnboardingBrevoConfig{Templates: map[string]map[string]map[string]int{
			onboarding.TemplateE1Connect: {onboarding.VariantDefault: {"en": 300}},
		}}})
		defer restore()
		owner := session.NewLocalClientSession(f.ctx, "", nil)
		defer owner.Cancel()
		deferred, err := OnboardingCampaignStep(&OnboardingCampaignStepArgs{NetworkId: afterOutbound, Step: onboarding.StepE1}, owner)
		if err != nil {
			t.Fatal(err)
		}
		if deferred.Action != onboarding.ActionDefer || deferred.NextStep != onboarding.StepE1 || deferred.NextSendAt == nil || deferred.NextSendAt.Before(now.Add(4*24*time.Hour-time.Minute)) {
			t.Errorf("E1 within 7 days of an outbound email: %+v", deferred)
		}
		sent, err := OnboardingCampaignStep(&OnboardingCampaignStepArgs{NetworkId: control, Step: onboarding.StepE1}, owner)
		if err != nil {
			t.Fatal(err)
		}
		if sent.Action != onboarding.ActionSend || sent.Template != onboarding.TemplateE1Connect {
			t.Errorf("E1 with no outbound email: %+v", sent)
		}
	})
}

// A step whose switch is on without a confirmation of its needs sends
// nothing: the scan opens no episode for an unconfirmed launch, and an
// unconfirmed follow-up is passed without a send.
func TestOutboundUnconfirmedSwitchSendsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		cfg := outboundTestConfig(outboundTeamTemplates()...)
		cfg.Outbound.Steps[reengagement.TemplateTeamLaunch][reengagement.VariantDefault].ConfirmedBy = ""
		f := newOutboundFixture(t, cfg)
		now := outboundTestScanTime()
		reader := f.reader("unconfirmed", outboundTestTeamExperiment, "control", "")
		result := f.scan(now)
		if result.Opened["outbound.team"] != 0 || result.Candidates["outbound.team"] != 1 {
			t.Fatalf("an unconfirmed launch opened %v, candidates %v", result.Opened, result.Candidates)
		}
		if row := f.row(reader); row != nil {
			t.Fatalf("episode %+v", row)
		}

		cfg = outboundTestConfig(outboundTeamTemplates()...)
		for _, step := range cfg.Outbound.Steps[reengagement.TemplateTeamFollow] {
			step.ConfirmedBy = ""
		}
		restore := model.Testing_SetReengagementConfig(cfg)
		defer restore()
		f.scan(now)
		row := f.row(reader)
		if row == nil || row.NextStep != reengagement.StepTeamLaunch {
			t.Fatalf("episode %+v", row)
		}
		launchAt := *row.NextSendAt
		if r := f.step(reader, launchAt); r.Action != reengagement.ActionSend {
			t.Fatalf("launch %+v", r)
		}
		model.SetNetworkOutboundAnswer(f.ctx, reader, reengagement.AnswerMachines, launchAt)
		follow := f.step(reader, launchAt.Add(7*24*time.Hour+time.Hour))
		if follow.Action != reengagement.ActionSkip || follow.NextStep != reengagement.StepTeamReply {
			t.Errorf("unconfirmed follow-up %+v", follow)
		}
		if sends := f.sendsTo(reader); len(sends) != 1 {
			t.Errorf("sends %d: the unconfirmed follow-up went", len(sends))
		}
	})
}

// team_3_reply goes to a reader who tapped an answer only while
// team_2_follow's complaint rate stays under its line, half the stop line:
// past it, the reply stops.
func TestOutboundReplyStopsOnceTheFollowUpsComplaintsPassItsLine(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		stopped := f.reader("stopped", outboundTestTeamExperiment, "control", "")
		replied := f.reader("replied", outboundTestTeamExperiment, "control", "")
		f.scan(now)
		toReply := func(networkId server.Id) time.Time {
			launchAt := *f.row(networkId).NextSendAt
			if r := f.step(networkId, launchAt); r.Action != reengagement.ActionSend {
				t.Fatalf("launch %+v", r)
			}
			model.SetNetworkOutboundAnswer(f.ctx, networkId, reengagement.AnswerOther, launchAt)
			if r := f.step(networkId, launchAt.Add(7*24*time.Hour+time.Hour)); r.Action != reengagement.ActionSend || r.Variant != reengagement.VariantGeneral {
				t.Fatalf("follow-up %+v", r)
			}
			return launchAt.Add(14*24*time.Hour + time.Hour)
		}
		// 1 spam report in 1,000 follow-ups is 0.1%, past the reply's 0.04%
		f.setStats(reengagement.TemplateTeamFollow, outboundTagStats{Requests: 1000, SpamReports: 1})
		if r := f.step(stopped, toReply(stopped)); r.Action != reengagement.ActionExit || r.ExitReason != reengagement.ExitReplyComplaints {
			t.Errorf("reply past the line: %+v", r)
		}
		if len(f.sendsTo(stopped)) != 2 {
			t.Error("the reply went past its line")
		}
		f.setStats(reengagement.TemplateTeamFollow, outboundTagStats{Requests: 1000})
		if r := f.step(replied, toReply(replied)); r.Action != reengagement.ActionSend || r.Template != reengagement.TemplateTeamReply {
			t.Errorf("reply under the line: %+v", r)
		}
	})
}

// The scan opens no more of a campaign's episodes once a wave's complaint
// rate passed its stop line (Brevo's spam reports of the wave's tag).
func TestOutboundStopsOpeningPastTheStopLine(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		waveDay := now.Add(-2 * 24 * time.Hour)
		f.wave(reengagement.OutboundCampaignTeam, outboundTestTeamExperiment, waveDay, now)
		reader := f.reader("after-the-stop", outboundTestTeamExperiment, "control", "")
		// 2 spam reports in 1,000 sends: 0.2%, past Team's 0.08%
		f.setStats(reengagement.OutboundWaveTag(reengagement.OutboundCampaignTeam, waveDay), outboundTagStats{Requests: 1000, SpamReports: 2})
		if result := f.scan(now); result.Opened["outbound.team"] != 0 || f.row(reader) != nil {
			t.Fatalf("opened past the stop line: %v", result.Opened)
		}
		// the judgment the monitor pages on; the relaunch, its steps off here,
		// is judged under its line by the same scan
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 1, 0, now)
		requireOutboundJudgment(t, reengagement.OutboundCampaignRelaunch, 0, 0, now)
		f.setStats(reengagement.OutboundWaveTag(reengagement.OutboundCampaignTeam, waveDay), outboundTagStats{Requests: 1000})
		later := now.Add(time.Hour)
		if result := f.scan(later); result.Opened["outbound.team"] != 1 {
			t.Errorf("under the line: %v", result.Opened)
		}
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 0, 0, later)
	})
}

// A campaign held at its stop line reads under it at the next scan once it
// is switched off, its first step or the whole stream, so the page the
// monitor raised on it clears: the gate returns before the line is read,
// and the scan still publishes its judgment.
func TestOutboundJudgmentClearsOnceAStoppedCampaignIsSwitchedOff(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		waveDay := now.Add(-2 * 24 * time.Hour)
		f.wave(reengagement.OutboundCampaignTeam, outboundTestTeamExperiment, waveDay, now)
		f.setStats(reengagement.OutboundWaveTag(reengagement.OutboundCampaignTeam, waveDay), outboundTagStats{Requests: 1000, SpamReports: 2})
		f.scan(now)
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 1, 0, now)

		// team_1_launch switched off: the scan stops at the step's switch
		cfg := outboundTestConfig(reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply)
		restore := model.Testing_SetReengagementConfig(cfg)
		defer restore()
		nextDay := now.Add(24 * time.Hour)
		f.scan(nextDay)
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 0, 0, nextDay)

		// back on and stopped again, then the whole stream off
		restoreOn := model.Testing_SetReengagementConfig(outboundTestConfig(outboundTeamTemplates()...))
		defer restoreOn()
		f.scan(nextDay.Add(time.Hour))
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 1, 0, nextDay.Add(time.Hour))
		off := outboundTestConfig(outboundTeamTemplates()...)
		off.Streams.Outbound = false
		restoreOff := model.Testing_SetReengagementConfig(off)
		defer restoreOff()
		f.scan(nextDay.Add(2 * time.Hour))
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 0, 0, nextDay.Add(2*time.Hour))
		requireOutboundJudgment(t, reengagement.OutboundCampaignRelaunch, 0, 0, nextDay.Add(2*time.Hour))
	})
}

// Complaint counts that do not read hold the campaign, fail closed, and the
// judgment says why: complaints unread, not stopped. Once they read under
// the line the campaign opens again.
func TestOutboundUnreadComplaintsHoldTheCampaignAndSaySo(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		now := outboundTestScanTime()
		waveDay := now.Add(-2 * 24 * time.Hour)
		f.wave(reengagement.OutboundCampaignTeam, outboundTestTeamExperiment, waveDay, now)
		reader := f.reader("while-unread", outboundTestTeamExperiment, "control", "")
		f.setStatsUnavailable(true)
		if result := f.scan(now); result.Opened["outbound.team"] != 0 || f.row(reader) != nil {
			t.Fatalf("opened while the counts did not read: %v", result.Opened)
		}
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 0, 1, now)
		f.setStatsUnavailable(false)
		later := now.Add(time.Hour)
		if result := f.scan(later); result.Opened["outbound.team"] != 1 {
			t.Errorf("the counts read under the line: %v", result.Opened)
		}
		requireOutboundJudgment(t, reengagement.OutboundCampaignTeam, 0, 0, later)
	})
}

// The relaunch opens its waves by lapse age, most recently active first:
// under 12 months, then 12 to 24, then over 24, one band a day, each a gap
// after the band before it last opened. A reader active within 31 days is
// not lapsed.
func TestOutboundRelaunchOpensItsWavesByLapseAge(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundRelaunchTemplates()...))
		now := outboundTestScanTime()
		lapsedReader := func(name string, lastConnect *time.Time, created time.Time) server.Id {
			networkId := f.reader(name, outboundTestRelaunchExperiment, "control", "")
			f.device(networkId, "17.1 pixel 8 pro")
			server.Tx(f.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(f.ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, created))
			})
			if lastConnect != nil {
				server.Raise(model.AddOnboardingEvent(f.ctx, &model.OnboardingEvent{NetworkId: networkId, Name: model.EventConnectDay, At: *lastConnect, ReceivedAt: now, Props: map[string]any{}}))
			}
			return networkId
		}
		twoMonths, eighteenMonths, thirtyMonths, tenDays := now.AddDate(0, -2, 0), now.AddDate(0, -18, 0), now.AddDate(0, -30, 0), now.AddDate(0, 0, -10)
		underYear := lapsedReader("under-12", &twoMonths, now.AddDate(-1, -6, 0))
		midBand := lapsedReader("12-to-24", &eighteenMonths, now.AddDate(-2, 0, 0))
		oldBand := lapsedReader("over-24", &thirtyMonths, now.AddDate(-3, 0, 0))
		active := lapsedReader("active", &tenDays, now.AddDate(-1, 0, 0))

		opened := func(day int) []server.Id {
			f.scan(now.Add(time.Duration(day) * 24 * time.Hour))
			out := []server.Id{}
			for _, networkId := range []server.Id{underYear, midBand, oldBand, active} {
				if row := f.row(networkId); row != nil && row.Stream == reengagement.StreamOutbound {
					out = append(out, networkId)
				}
			}
			return out
		}
		if got := opened(0); !slices.Equal(got, []server.Id{underYear}) {
			t.Fatalf("day 0 opened %v, want the under-12 band alone", got)
		}
		if got := opened(1); len(got) != 1 {
			t.Fatalf("day 1 opened %v: the next band waits two days", got)
		}
		if got := opened(2); !slices.Equal(got, []server.Id{underYear, midBand}) {
			t.Fatalf("day 2 opened %v, want the 12-to-24 band", got)
		}
		if got := opened(3); len(got) != 2 {
			t.Fatalf("day 3 opened %v", got)
		}
		if got := opened(4); !slices.Equal(got, []server.Id{underYear, midBand, oldBand}) {
			t.Fatalf("day 4 opened %v, want the over-24 band", got)
		}
		starts := model.ListNetworkReengagementEpisodeStarts(f.ctx, oldBand, 10)
		if len(starts) != 1 || starts[0].Band != 2 || starts[0].Campaign != reengagement.OutboundCampaignRelaunch {
			t.Errorf("the over-24 band's start %+v", starts)
		}
		// Burner, then Bot 7 days later
		row := f.row(underYear)
		burner := f.step(underYear, *row.NextSendAt)
		if burner.Action != reengagement.ActionSend || burner.Template != reengagement.TemplateRelaunchBurner || burner.NextStep != reengagement.StepRelaunchBot {
			t.Fatalf("burner %+v", burner)
		}
		if bot := f.step(underYear, row.NextSendAt.Add(7*24*time.Hour+time.Hour)); bot.Action != reengagement.ActionSend || bot.Template != reengagement.TemplateRelaunchBot {
			t.Errorf("bot %+v", bot)
		}
		if sends := f.sendsTo(underYear); len(sends) != 2 || !strings.Contains(outboundParam(sends[0], "cta_url"), "/o/burner?t=") {
			t.Errorf("relaunch sends %d", len(sends))
		}
	})
}

// A gmail.com reader with no desktop or CLI client and no Pro is not in the
// Team audience; one with a Mac is. The day's Gmail limit holds the rest.
func TestOutboundGmailReaderIsNotInTheTeamAudience(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		cfg := outboundTestConfig(outboundTeamTemplates()...)
		cfg.Outbound.GmailDailyLimit = 1
		f := newOutboundFixture(t, cfg)
		now := outboundTestScanTime()
		phoneOnly := f.reader("phone-only", outboundTestTeamExperiment, "control", "reader-{id}@gmail.com")
		f.device(phoneOnly, "17.1 pixel 8 pro")
		withMac := f.reader("with-mac", outboundTestTeamExperiment, "control", "reader-{id}@gmail.com")
		f.device(withMac, "15.7.9 macbook air (m1, 2020)")
		withCli := f.reader("with-cli", outboundTestTeamExperiment, "control", "reader-{id}@gmail.com")
		f.device(withCli, "ur")
		result := f.scan(now)
		if row := f.row(phoneOnly); row != nil {
			t.Errorf("a gmail.com phone-only reader got an episode: %+v", row)
		}
		// both are at work, and the Gmail limit of 1 opens one of them today
		if result.Opened["outbound.team"] != 1 {
			t.Fatalf("opened %v", result.Opened)
		}
		f.scan(now.Add(24 * time.Hour))
		for name, networkId := range map[string]server.Id{"with a Mac": withMac, "with the CLI": withCli} {
			if row := f.row(networkId); row == nil || row.Stream != reengagement.StreamOutbound {
				t.Errorf("a gmail.com reader %s: %+v", name, row)
			}
		}
	})
}

// outboundTestScanTime is today's scan, 02:30 UTC, the hour the daily scan
// runs: each test's clock, so the send windows fall alike whatever the hour
// the test runs at.
func outboundTestScanTime() time.Time {
	return dayStart(server.NowUtc()).Add(2*time.Hour + 30*time.Minute)
}

// A scan that is cut off while it opens a campaign's episode leaves the network
// without an episode, a step or a start event, and the next scan opens it with
// one of each: an episode without its step would never send and would keep the
// network out of every later one, and one without its start event would not
// hold back a second launch.
func TestOutboundScanCutOffWhileItOpensLeavesTheNetworkToTheNext(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		ctx, cancel := context.WithTimeout(f.ctx, 60*time.Second)
		defer cancel()
		now := outboundTestScanTime()
		networkId := f.reader("cut-off", outboundTestTeamExperiment, "control", "")
		stored := func() (steps int, starts int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE function_name LIKE '%ReengagementStep' AND args_json LIKE '%' || $1 || '%'`, networkId.String()).Scan(&steps))
			})
			return steps, len(model.ListNetworkReengagementEpisodeStarts(ctx, networkId, 10))
		}

		// the scan ends exactly while it schedules the first step
		cutCtx, cut := context.WithCancel(ctx)
		defer cut()
		done := make(chan error, 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE pending_task IN ACCESS EXCLUSIVE MODE`))
			go func() {
				owner := session.NewLocalClientSession(cutCtx, "", nil)
				defer owner.Cancel()
				var err error
				server.HandleError(func() { _, err = reengagementScanAt(&ReengagementScanArgs{}, owner, now) }, func(e error) { err = e })
				done <- err
			}()
			for waiting := false; !waiting; {
				select {
				case err := <-done:
					t.Fatalf("the scan ended before it scheduled a step: %v", err)
				case <-ctx.Done():
					t.Fatal("the scan never scheduled a step")
				case <-time.After(10 * time.Millisecond):
				}
				server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'pending_task'::regclass AND NOT granted)`).Scan(&waiting))
			}
			cut()
			if err := <-done; err == nil {
				t.Fatal("the cut-off scan finished")
			}
		}, server.OptNoRetry())
		if steps, starts := stored(); f.row(networkId) != nil || steps != 0 || starts != 0 {
			t.Fatalf("the cut-off scan left the episode %+v with %d steps and %d start events", f.row(networkId), steps, starts)
		}

		for i, want := range []int{1, 0} {
			if result := f.scan(now); result.Opened["outbound.team"] != want {
				t.Fatalf("scan %d after the cut opened %v, want %d", i, result.Opened, want)
			}
			if steps, starts := stored(); f.row(networkId) == nil || f.row(networkId).Episode != 1 || steps != 1 || starts != 1 {
				t.Fatalf("scan %d after the cut left the episode %+v with %d steps and %d start events, want one of each", i, f.row(networkId), steps, starts)
			}
		}
	})
}

// A band waits on every band before it: with no reader lapsed 12 to 24
// months, the over-24 band still waits two days after the under-12 band
// last opened.
func TestOutboundRelaunchWaitsOnEveryEarlierBand(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundRelaunchTemplates()...))
		now := outboundTestScanTime()
		reader := func(name string, lastConnect *time.Time, created time.Time) server.Id {
			networkId := f.reader(name, outboundTestRelaunchExperiment, "control", "")
			f.device(networkId, "17.1 pixel 8 pro")
			server.Tx(f.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(f.ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, created))
			})
			if lastConnect != nil {
				server.Raise(model.AddOnboardingEvent(f.ctx, &model.OnboardingEvent{NetworkId: networkId, Name: model.EventConnectDay, At: *lastConnect, ReceivedAt: now, Props: map[string]any{}}))
			}
			return networkId
		}
		twoMonths, thirtyMonths := now.AddDate(0, -2, 0), now.AddDate(0, -30, 0)
		recent := reader("under-12", &twoMonths, now.AddDate(-1, 0, 0))
		old := reader("over-24", &thirtyMonths, now.AddDate(-3, 0, 0))
		f.scan(now)
		if f.row(recent) == nil || f.row(old) != nil {
			t.Fatal("day 0 opens the under-12 band alone")
		}
		f.scan(now.Add(24 * time.Hour))
		if f.row(old) != nil {
			t.Fatal("the over-24 band opened a day after the under-12 band")
		}
		f.scan(now.Add(2 * 24 * time.Hour))
		if row := f.row(old); row == nil || row.Stream != reengagement.StreamOutbound {
			t.Fatalf("day 2: %+v", row)
		}
	})
}

// A reader with no connection on record, RE's decision 4's legacy backlog,
// is left out of the relaunch until its switch is on; on, the account's age
// bounds its lapse and places its wave.
func TestOutboundRelaunchLeavesLegacyReadersOutUnlessTurnedOn(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundRelaunchTemplates()...))
		now := outboundTestScanTime()
		legacy := f.reader("legacy", outboundTestRelaunchExperiment, "control", "")
		f.device(legacy, "17.1 pixel 8 pro")
		server.Tx(f.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(f.ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, legacy, now.AddDate(0, -18, 0)))
		})
		if result := f.scan(now); result.Opened["outbound.relaunch"] != 0 || f.row(legacy) != nil {
			t.Fatalf("a legacy reader was opened while the switch is off: %v", result.Opened)
		}
		cfg := outboundTestConfig(outboundRelaunchTemplates()...)
		cfg.Outbound.Relaunch.LegacyReaders = true
		restore := model.Testing_SetReengagementConfig(cfg)
		defer restore()
		if result := f.scan(now); result.Opened["outbound.relaunch"] != 1 {
			t.Fatalf("the switch on: opened %v", result.Opened)
		}
		starts := model.ListNetworkReengagementEpisodeStarts(f.ctx, legacy, 10)
		if len(starts) != 1 || starts[0].Band != 1 {
			t.Errorf("an account 18 months old is in the 12-to-24 band: %+v", starts)
		}
	})
}
