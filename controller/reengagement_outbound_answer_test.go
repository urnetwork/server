// SPDX-License-Identifier: MPL-2.0

package controller

// The outbound answer page's routes (reengagement_outbound_answer.go), each run
// against the private store with the fixture's Brevo stand-in. The links come
// from a launch email the engine sent, so a test presses what a reader would.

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// Sends team_1_launch to a new reader, and returns the network and the token
// its answer links carry. The scan ran yesterday, so the episode starts in the
// past whatever the hour the test runs at.
func (self *outboundFixture) launched(name string) (networkId server.Id, token string) {
	networkId = self.reader(name, outboundTestTeamExperiment, "control", "")
	self.scan(outboundTestScanTime().Add(-24 * time.Hour))
	row := self.row(networkId)
	if row == nil || row.NextStep != reengagement.StepTeamLaunch {
		self.t.Fatalf("no Team episode: %+v", row)
	}
	if launch := self.step(networkId, *row.NextSendAt); launch.Action != reengagement.ActionSend {
		self.t.Fatalf("launch %+v", launch)
	}
	sends := self.sendsTo(networkId)
	if len(sends) != 1 {
		self.t.Fatalf("launch sends %d", len(sends))
	}
	for _, answer := range reengagement.LaunchAnswers(onboarding.TeamAnswerVersion) {
		_, path, found := strings.Cut(outboundParam(sends[0], "job_url_"+answer), "/f/")
		linkToken, query, _ := strings.Cut(path, "?")
		if !found || query != "job="+answer || (token != "" && token != linkToken) {
			self.t.Fatalf("the %s link is %q", answer, outboundParam(sends[0], "job_url_"+answer))
		}
		token = linkToken
	}
	return
}

// Numbers the test visitors' addresses.
var outboundTestVisitorCount atomic.Uint32

// A reader's browser: no sign-in, and an address of its own, so a test that
// presses often spends no one's budget but its own.
func (self *outboundFixture) visitor() *session.ClientSession {
	visitor := session.Testing_CreateClientSession(self.ctx, nil)
	visitor.ClientAddress = fmt.Sprintf("[2001:db8:%x::1]:4000", outboundTestVisitorCount.Add(1))
	self.t.Cleanup(visitor.Cancel)
	return visitor
}

func (self *outboundFixture) open(token string, job string) *OnboardingFeedbackTokenResult {
	result, err := OnboardingFeedbackToken(token, "", "", job, self.visitor())
	if err != nil {
		self.t.Fatal("open", err)
	}
	return result
}

func (self *outboundFixture) press(token string, answer string) *OnboardingAnswerResult {
	result, err := OnboardingAnswer(&OnboardingAnswerArgs{Token: token, Answer: answer}, self.visitor())
	if err != nil {
		self.t.Fatal("press", err)
	}
	return result
}

// Exercises an original link and its token-only call contract.
func (self *outboundFixture) legacyLaunch(name string) (server.Id, string) {
	networkId, _ := self.launched(name)
	return networkId, outboundTestToken(self.t, networkId, onboarding.StepTm1, false)
}

func (self *outboundFixture) askCall(token string) *OnboardingAnswerCallResult {
	return self.confirmCall(token, "")
}

// Request a call as the visitor who submitted the answer and return the confirmation.
func (self *outboundFixture) confirmCall(token string, answer string) *OnboardingAnswerCallResult {
	result, err := OnboardingAnswerCall(&OnboardingAnswerCallArgs{Token: token, Answer: answer}, self.visitor())
	if err != nil {
		self.t.Fatal("ask for a call", err)
	}
	return result
}

// The network's events of a name, oldest first.
func (self *outboundFixture) events(networkId server.Id, name string) []*model.OnboardingEvent {
	out := []*model.OnboardingEvent{}
	for _, event := range model.ListOnboardingEvents(self.ctx, networkId, 500) {
		if event.Name == name {
			out = append(out, event)
		}
	}
	slices.SortStableFunc(out, func(a *model.OnboardingEvent, b *model.OnboardingEvent) int { return a.At.Compare(b.At) })
	return out
}

// The waiting call emails of every network, with how many of their rows keep
// anything of the request that made them.
func (self *outboundFixture) callTasks() (args []*OutboundCallEmailArgs, withRequest int) {
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			self.ctx,
			`
				SELECT args_json, client_address_hash IS NOT NULL OR client_by_jwt_json IS NOT NULL
				FROM pending_task
				WHERE function_name = $1
				ORDER BY task_id
			`,
			task.NewTaskTarget(OutboundCallEmail).TargetFunctionName(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var argsJson string
				var request bool
				server.Raise(result.Scan(&argsJson, &request))
				a := &OutboundCallEmailArgs{}
				server.Raise(json.Unmarshal([]byte(argsJson), a))
				args = append(args, a)
				if request {
					withRequest++
				}
			}
		})
	})
	return
}

// Brevo's sends to the support inbox.
func (self *outboundFixture) supportSends() []map[string]any {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	out := []map[string]any{}
	for _, send := range self.sends {
		to, _ := send["to"].([]any)
		for _, address := range to {
			if m, _ := address.(map[string]any); m != nil && m["email"] == "support@ur.io" {
				out = append(out, send)
			}
		}
	}
	return out
}

func (self *outboundFixture) requireNothingSaved(networkId server.Id, what string) {
	self.t.Helper()
	if row := self.row(networkId); row == nil || row.Reason != "" || row.ReasonAt != nil {
		self.t.Errorf("%s saved an answer: %+v", what, row)
	}
	for _, name := range []string{model.EventReengageOutboundAnswerSaved, model.EventReengageOutboundCallAsked, model.EventReengageReason} {
		if events := self.events(networkId, name); len(events) != 0 {
			self.t.Errorf("%s wrote %s", what, name)
		}
	}
	if tasks, _ := self.callTasks(); len(tasks) != 0 {
		self.t.Errorf("%s scheduled %d call emails", what, len(tasks))
	}
}

// A signed token of a step, good for an hour or past its life.
func outboundTestToken(t testing.TB, networkId server.Id, flowStep string, expired bool) string {
	t.Helper()
	expiresAt := server.NowUtc().Add(time.Hour)
	if expired {
		expiresAt = server.NowUtc().Add(-time.Hour)
	}
	token, err := onboarding.NewToken(&onboarding.TokenClaims{NetworkId: networkId, Step: onboarding.SlugFeedback, FlowStep: flowStep, ExpiresAt: expiresAt.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Opening an answer link, twice and all seven, as a mail scanner does, answers
// what each link stands for and saves nothing. Once an answer is saved, the
// page is told that one is, and not which.
func TestOutboundOpeningAnAnswerLinkSavesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("scanned")
		for range 2 {
			for _, answer := range reengagement.LaunchAnswers(onboarding.TeamAnswerVersion) {
				got := f.open(token, answer)
				want := OnboardingFeedbackTokenResult{Ok: true, AnswerVersion: onboarding.TeamAnswerVersion, Locale: "en", Step: onboarding.SlugFeedback, Answer: answer, FollowUp: reengagement.OutboundFollowUp(answer)}
				if *got != want {
					t.Errorf("the %s link answers %+v, want %+v", answer, *got, want)
				}
			}
		}
		// a link whose answer was cut off still opens the page, and R2's and the
		// onboarding emails' queries mean nothing on it
		bare, err := OnboardingFeedbackToken(token, "4", "stopped", "", f.visitor())
		if want := (OnboardingFeedbackTokenResult{Ok: true, AnswerVersion: onboarding.TeamAnswerVersion, Locale: "en", Step: onboarding.SlugFeedback}); err != nil || *bare != want {
			t.Errorf("a link with no answer: %+v %v", bare, err)
		}
		for _, job := range []string{"stopped", "Agents", "agents ", "agents,files"} {
			if got := f.open(token, job); *got != (OnboardingFeedbackTokenResult{Error: "invalid"}) {
				t.Errorf("job %q: %+v", job, got)
			}
		}
		f.requireNothingSaved(networkId, "opening a link")

		if result := f.press(token, reengagement.AnswerBill); !result.Ok {
			t.Fatalf("press %+v", result)
		}
		got := f.open(token, reengagement.AnswerAgents)
		want := OnboardingFeedbackTokenResult{Ok: true, AnswerVersion: onboarding.TeamAnswerVersion, Locale: "en", Step: onboarding.SlugFeedback, Answer: reengagement.AnswerAgents, FollowUp: reengagement.VariantProduct, AnswerSaved: true}
		if *got != want {
			t.Errorf("after a press: %+v, want %+v", *got, want)
		}
		if row := f.row(networkId); row.Reason != reengagement.AnswerBill {
			t.Errorf("opening another link changed the answer to %q", row.Reason)
		}
	})
}

// A press saves the answer with its event, a press with another answer changes
// it, and the same answer again changes nothing. The follow-up is the last
// answer's.
func TestOutboundPressSavesTheAnswerAndASecondChangesIt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("presses")
		if got, want := *f.press(token, reengagement.AnswerAgents), (OnboardingAnswerResult{Ok: true, CallAvailable: true, Answer: reengagement.AnswerAgents, FollowUp: reengagement.VariantProduct}); got != want {
			t.Fatalf("first press %+v, want %+v", got, want)
		}
		row := f.row(networkId)
		if row.Reason != reengagement.AnswerAgents || row.ReasonAt == nil || row.NextStep != reengagement.StepTeamFollow || row.Exited() {
			t.Fatalf("after the first press %+v", row)
		}
		events := f.events(networkId, model.EventReengageOutboundAnswerSaved)
		if len(events) != 1 {
			t.Fatalf("%d answer events", len(events))
		}
		if e := events[0]; len(e.Props) != 3 || e.Props["answer"] != "agents" || e.Props["follow_up"] != "product" || e.Props["flow_step"] != "tm1" || e.Experiment != outboundTestTeamExperiment || e.Variant != "control" {
			t.Errorf("first event %+v", e)
		}

		if got, want := *f.press(token, reengagement.AnswerSecurity), (OnboardingAnswerResult{Ok: true, CallAvailable: true, Answer: reengagement.AnswerSecurity, FollowUp: reengagement.VariantSecurity}); got != want {
			t.Fatalf("second press %+v, want %+v", got, want)
		}
		changed := f.row(networkId)
		if changed.Reason != reengagement.AnswerSecurity || !row.ReasonAt.Before(*changed.ReasonAt) {
			t.Fatalf("after the second press %+v", changed)
		}
		events = f.events(networkId, model.EventReengageOutboundAnswerSaved)
		if len(events) != 2 || events[1].Props["answer"] != "security" || events[1].Props["follow_up"] != "security" || events[1].Props["changed"] != true {
			t.Fatalf("events after the second press %+v", events)
		}

		// a double tap
		if got := f.press(token, reengagement.AnswerSecurity); !got.Ok {
			t.Errorf("the same answer again %+v", got)
		}
		if again := f.row(networkId); !again.ReasonAt.Equal(*changed.ReasonAt) || len(f.events(networkId, model.EventReengageOutboundAnswerSaved)) != 2 {
			t.Errorf("the same answer again saved: %+v", again)
		}

		follow := f.step(networkId, changed.StartedAt.Add(8*24*time.Hour))
		if follow.Action != reengagement.ActionSend || follow.Variant != reengagement.VariantSecurity {
			t.Errorf("the follow-up of the last answer %+v", follow)
		}
		// a later press still counts until the campaign ends for the reader
		if got := f.press(token, reengagement.AnswerDomain); !got.Ok || f.row(networkId).Reason != reengagement.AnswerDomain {
			t.Errorf("a press after the follow-up %+v", got)
		}
	})
}

// A press once the episode has ended saves nothing, and neither does one while
// another episode of the stream or of the engine is the network's latest.
func TestOutboundPressAfterTheEpisodeEndedSavesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("ended")
		f.press(token, reengagement.AnswerMachines)
		now := server.NowUtc()
		ended := OnboardingAnswerResult{Error: "ended"}
		endedCall := OnboardingAnswerCallResult{Error: "ended"}
		requireEnded := func(when string, reason string) {
			t.Helper()
			if got := f.press(token, reengagement.AnswerAgents); *got != ended {
				t.Errorf("%s: press %+v", when, got)
			}
			if got := f.confirmCall(token, reengagement.AnswerMachines); *got != endedCall {
				t.Errorf("%s: call %+v", when, got)
			}
			if row := f.row(networkId); row.Reason != reason {
				t.Errorf("%s: the answer is %q", when, row.Reason)
			}
			if saved, asked := len(f.events(networkId, model.EventReengageOutboundAnswerSaved)), len(f.events(networkId, model.EventReengageOutboundCallAsked)); saved != 1 || asked != 0 {
				t.Errorf("%s: %d answer events, %d call events", when, saved, asked)
			}
			if tasks, _ := f.callTasks(); len(tasks) != 0 {
				t.Errorf("%s: %d call emails", when, len(tasks))
			}
		}
		if !model.ExitNetworkReengagement(f.ctx, networkId, reengagement.ExitOptOut, now) {
			t.Fatal("exit")
		}
		requireEnded("after an opt-out", reengagement.AnswerMachines)
		for stream, step := range map[string]string{
			reengagement.StreamOutbound: reengagement.StepRelaunchBot,
			reengagement.StreamLapsed:   reengagement.StepR2,
		} {
			model.ExitNetworkReengagement(f.ctx, networkId, reengagement.ExitDone, now)
			if !model.StartNetworkReengagement(f.ctx, &model.NetworkReengagement{NetworkId: networkId, Stream: stream, StartedAt: now, NextStep: step}, now.Add(time.Hour), now) {
				t.Fatal("start", stream, step)
			}
			requireEnded("during a "+stream+" episode at "+step, "")
		}
	})
}

// A token from another step, a forged or expired token and a choice outside
// the signed version save nothing.
func TestOutboundPressRefusesOtherTokensAndAnswers(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("refused")
		refuse := func(what string, token string, want string) {
			t.Helper()
			if got := f.press(token, reengagement.AnswerAgents); *got != (OnboardingAnswerResult{Error: want}) {
				t.Errorf("%s: press %+v, want %s", what, got, want)
			}
			if got := f.askCall(token); *got != (OnboardingAnswerCallResult{Error: want}) {
				t.Errorf("%s: call %+v, want %s", what, got, want)
			}
		}
		otherSteps := []string{"", onboarding.StepE4, onboarding.StepR2, onboarding.StepW1, onboarding.StepT1, onboarding.StepTm2, onboarding.StepTm3, onboarding.StepRl1, onboarding.StepRl2}
		for _, step := range otherSteps {
			refuse("a token of step "+step, outboundTestToken(t, networkId, step, false), "invalid")
			refuse("an expired token of step "+step, outboundTestToken(t, networkId, step, true), "invalid")
		}
		refuse("an expired launch token", outboundTestToken(t, networkId, onboarding.StepTm1, true), "expired")
		body, signature, _ := strings.Cut(token, ".")
		refuse("a forged token", body+"."+strings.Repeat("A", len(signature)), "invalid")
		refuse("no token", "", "invalid")
		for _, answer := range []string{"", "stopped", "Agents", "agents ", "agents,files"} {
			if got := f.press(token, answer); *got != (OnboardingAnswerResult{Error: "invalid"}) {
				t.Errorf("answer %q: %+v", answer, got)
			}
		}
		// the read route gives another outbound email's token no answer
		for _, step := range []string{onboarding.StepTm2, onboarding.StepTm3, onboarding.StepRl1, onboarding.StepRl2} {
			other := outboundTestToken(t, networkId, step, false)
			if got := f.open(other, reengagement.AnswerAgents); *got != (OnboardingFeedbackTokenResult{Error: "invalid"}) {
				t.Errorf("a %s link with an answer: %+v", step, got)
			}
			if got := f.open(other, ""); *got != (OnboardingFeedbackTokenResult{Ok: true, Step: onboarding.SlugFeedback}) {
				t.Errorf("a %s link with none: %+v", step, got)
			}
		}
		// a launch token of a network the campaign never reached
		stranger := server.NewId()
		refuse("a network with no episode", outboundTestToken(t, stranger, onboarding.StepTm1, false), "ended")
		f.requireNothingSaved(networkId, "a refused press")
	})
}

// An R2 email's answer keeps today's behaviour: opening its link is the
// answer, recorded and routed at once, and an answer of the launch email's on
// it means nothing.
func TestOutboundLeavesR2AnswersAsTheyAre(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId := f.reader("r2", outboundTestTeamExperiment, "control", "")
		now := server.NowUtc()
		if !model.StartNetworkReengagement(f.ctx, &model.NetworkReengagement{NetworkId: networkId, Stream: reengagement.StreamLapsed, StartedAt: now.Add(-7 * 24 * time.Hour), NextStep: reengagement.StepR3}, now, now) {
			t.Fatal("lapsed episode")
		}
		got, err := OnboardingFeedbackToken(outboundTestToken(t, networkId, onboarding.StepR2, false), "", reengagement.ReasonSlow, reengagement.AnswerAgents, f.visitor())
		if want := (OnboardingFeedbackTokenResult{Ok: true, Step: onboarding.SlugFeedback, Reason: reengagement.AppReason(reengagement.ReasonSlow)}); err != nil || *got != want {
			t.Fatalf("an R2 answer %+v %v, want %+v", got, err, want)
		}
		if row := f.row(networkId); row.Reason != reengagement.ReasonSlow || !row.Exited() {
			t.Errorf("an R2 answer routes: %+v", row)
		}
		if events := f.events(networkId, model.EventReengageReason); len(events) != 1 || events[0].Props["reason"] != reengagement.ReasonSlow {
			t.Errorf("R2 events %+v", events)
		}
		if events := f.events(networkId, model.EventReengageOutboundAnswerSaved); len(events) != 0 {
			t.Errorf("an R2 link saved a launch answer: %+v", events)
		}
	})
}

// A yes to the call is recorded once and sends the support inbox one email:
// from the campaign's sender, a reply going to the reader, saying only that
// the reader asked for a call and which answer they tapped. A second press
// records and sends nothing more.
func TestOutboundCallYesSendsOneEmail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("asks")
		f.press(token, reengagement.AnswerAgents)
		for range 2 {
			if got := f.confirmCall(token, reengagement.AnswerAgents); *got != (OnboardingAnswerCallResult{Ok: true}) {
				t.Fatalf("call %+v", got)
			}
		}
		events := f.events(networkId, model.EventReengageOutboundCallAsked)
		if len(events) != 1 || len(events[0].Props) != 2 || events[0].Props["answer"] != "agents" || events[0].Props["flow_step"] != "tm1" || events[0].Experiment != outboundTestTeamExperiment || events[0].Variant != "control" {
			t.Fatalf("call events %+v", events)
		}
		tasks, withRequest := f.callTasks()
		if len(tasks) != 1 || withRequest != 0 || tasks[0].NetworkId != networkId || tasks[0].Answer != reengagement.AnswerAgents || tasks[0].Episode != f.row(networkId).Episode {
			t.Fatalf("call emails %+v, %d with the request's address", tasks, withRequest)
		}
		if sends := f.supportSends(); len(sends) != 0 {
			t.Fatalf("the press itself sent %d emails", len(sends))
		}
		result, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc())
		if err != nil || result.Outcome != outboundCallSent || result.RetryAt != nil {
			t.Fatalf("send %+v %v", result, err)
		}
		sends := f.supportSends()
		if len(sends) != 1 {
			t.Fatalf("%d emails to support", len(sends))
		}
		_, readerEmail, _ := model.GetNetworkAdminUserAuth(f.ctx, networkId)
		want := map[string]any{
			"sender":      map[string]any{"name": "Brien at URnetwork", "email": "support@ur.io"},
			"to":          []any{map[string]any{"email": "support@ur.io"}},
			"replyTo":     map[string]any{"email": readerEmail},
			"subject":     "A reader asked for a call about Team",
			"textContent": "A reader of the Team launch email asked for a call about Team.\n\nThe answer they tapped: Agents that get stuck\n",
			"htmlContent": "<p>A reader of the Team launch email asked for a call about Team.</p><p>The answer they tapped: Agents that get stuck</p>",
			"tags":        []any{"outbound_call"},
		}
		got, err := json.Marshal(sends[0])
		server.Raise(err)
		wantJson, err := json.Marshal(want)
		server.Raise(err)
		if string(got) != string(wantJson) {
			t.Errorf("the email is %s, want %s", got, wantJson)
		}
		// it is no campaign send: the one-a-week rule and the reader's row do
		// not see it
		if emails := model.ListNetworkReengagementEmails(f.ctx, networkId); len(emails) != 1 {
			t.Errorf("%d campaign sends", len(emails))
		}
		if row := f.row(networkId); row.Exited() || row.NextStep != reengagement.StepTeamFollow {
			t.Errorf("the yes moved the episode: %+v", row)
		}
		// a third press, after the send
		if got := f.confirmCall(token, reengagement.AnswerAgents); !got.Ok || len(f.events(networkId, model.EventReengageOutboundCallAsked)) != 1 {
			t.Errorf("a press after the send %+v", got)
		}
		if tasks, _ := f.callTasks(); len(tasks) != 1 {
			t.Errorf("%d call emails after the send", len(tasks))
		}
	})
}

// A reader may ask for a call without saving an answer: the yes names none, as
// the link alone saves none, and so does the email.
func TestOutboundCallYesWithNoSavedAnswerNamesNone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.legacyLaunch("no-answer")
		f.open(token, reengagement.AnswerSecurity)
		if got := f.askCall(token); !got.Ok {
			t.Fatalf("call %+v", got)
		}
		events := f.events(networkId, model.EventReengageOutboundCallAsked)
		if len(events) != 1 || len(events[0].Props) != 1 || events[0].Props["flow_step"] != "tm1" {
			t.Errorf("call event %+v", events)
		}
		tasks, _ := f.callTasks()
		if len(tasks) != 1 || tasks[0].Answer != "" {
			t.Fatalf("call emails %+v", tasks)
		}
		if _, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		if sends := f.supportSends(); len(sends) != 1 || sends[0]["textContent"] != "A reader of the Team launch email asked for a call about Team.\n\nThey have not saved an answer.\n" {
			t.Errorf("emails %+v", sends)
		}
		if row := f.row(networkId); row.Reason != "" {
			t.Errorf("asking for a call saved the answer %q", row.Reason)
		}
	})
}

// Two presses at the same moment record one yes and one email, and two presses
// of one answer write one event.
func TestOutboundPressesAtOnceCountOnce(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("at-once")
		if !f.press(token, reengagement.AnswerOther).Ok {
			t.Fatal("save before asking")
		}
		const presses = 8
		start := make(chan struct{})
		var wait sync.WaitGroup
		failures := make(chan string, 2*presses)
		for range presses {
			visitors := []*session.ClientSession{f.visitor(), f.visitor()}
			wait.Add(2)
			go func() {
				defer wait.Done()
				<-start
				if got, err := OnboardingAnswer(&OnboardingAnswerArgs{Token: token, Answer: reengagement.AnswerOther}, visitors[0]); err != nil || !got.Ok {
					failures <- "an answer press failed"
				}
			}()
			go func() {
				defer wait.Done()
				<-start
				if got, err := OnboardingAnswerCall(&OnboardingAnswerCallArgs{Token: token, Answer: reengagement.AnswerOther}, visitors[1]); err != nil || !got.Ok {
					failures <- "a call press failed"
				}
			}()
		}
		close(start)
		wait.Wait()
		close(failures)
		for failure := range failures {
			t.Error(failure)
		}
		if saved, asked := len(f.events(networkId, model.EventReengageOutboundAnswerSaved)), len(f.events(networkId, model.EventReengageOutboundCallAsked)); saved != 1 || asked != 1 {
			t.Errorf("%d answer events and %d call events, want one of each", saved, asked)
		}
		if tasks, _ := f.callTasks(); len(tasks) != 1 {
			t.Errorf("%d call emails", len(tasks))
		}
	})
}

// With the program switched off no email may leave: the route promises no
// call, and a yes recorded before waits until it is on again, or until it is
// too old to send.
func TestOutboundCallWaitsWhileTheProgramIsOff(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		askedNetworkId, askedToken := f.legacyLaunch("asked-before")
		lateNetworkId, lateToken := f.legacyLaunch("asks-while-off")
		if got := f.askCall(askedToken); !got.Ok {
			t.Fatalf("call %+v", got)
		}
		off := outboundTestConfig(outboundTeamTemplates()...)
		off.Enabled = false
		off.Outbound.Call.HoldWaitMinutes = 30
		restore := model.Testing_SetReengagementConfig(off)
		if got := f.askCall(lateToken); *got != (OnboardingAnswerCallResult{Error: "unavailable"}) {
			t.Errorf("a call while off %+v", got)
		}
		if events := f.events(lateNetworkId, model.EventReengageOutboundCallAsked); len(events) != 0 {
			t.Errorf("a call while off recorded %+v", events)
		}
		// an answer sends nothing, so it is saved either way
		if got := f.press(lateToken, reengagement.AnswerFiles); !got.Ok {
			t.Errorf("an answer while off %+v", got)
		}
		tasks, _ := f.callTasks()
		if len(tasks) != 1 || tasks[0].NetworkId != askedNetworkId {
			t.Fatalf("call emails %+v", tasks)
		}
		now := server.NowUtc()
		held, err := outboundCallEmailAt(tasks[0], f.owner, now)
		if err != nil || held.Outcome != outboundCallHeld || held.RetryAt == nil || !held.RetryAt.Equal(now.Add(30*time.Minute)) {
			t.Fatalf("while off %+v %v", held, err)
		}
		server.Tx(f.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(f.ctx, `DELETE FROM pending_task WHERE function_name = $1`, task.NewTaskTarget(OutboundCallEmail).TargetFunctionName()))
			server.Raise(OutboundCallEmailPost(tasks[0], held, f.owner, tx))
		})
		if again, _ := f.callTasks(); len(again) != 1 || again[0].NetworkId != askedNetworkId {
			t.Errorf("the held email is not scheduled again: %+v", again)
		}
		if tooOld, err := outboundCallEmailAt(tasks[0], f.owner, now.Add(46*24*time.Hour)); err != nil || tooOld.Outcome != outboundCallDropped || tooOld.RetryAt != nil {
			t.Errorf("46 days on %+v %v", tooOld, err)
		}
		if sends := f.supportSends(); len(sends) != 0 {
			t.Fatalf("%d emails left while the program was off", len(sends))
		}
		restore()
		if sent, err := outboundCallEmailAt(tasks[0], f.owner, now.Add(time.Hour)); err != nil || sent.Outcome != outboundCallSent {
			t.Errorf("on again %+v %v", sent, err)
		}
		server.Tx(f.ctx, func(tx server.PgTx) {
			server.Raise(OutboundCallEmailPost(tasks[0], &OutboundCallEmailResult{Outcome: outboundCallSent}, f.owner, tx))
		})
		if sends := f.supportSends(); len(sends) != 1 {
			t.Errorf("%d emails once on again", len(sends))
		}
	})
}

// A reader with no email address left is promised no call, and one who loses
// the address between the press and the send is not written about.
func TestOutboundCallNeedsAnAddressToReplyTo(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		gone, goneToken := f.legacyLaunch("address-gone")
		loses, losesToken := f.legacyLaunch("loses-address")
		dropAddress := func(networkId server.Id) {
			server.Tx(f.ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(f.ctx, `UPDATE network_user SET user_auth = NULL FROM network WHERE network.network_id = $1 AND network_user.user_id = network.admin_user_id`, networkId))
			})
		}
		dropAddress(gone)
		if got := f.askCall(goneToken); *got != (OnboardingAnswerCallResult{Error: "unavailable"}) || len(f.events(gone, model.EventReengageOutboundCallAsked)) != 0 {
			t.Errorf("a call with no address %+v", got)
		}
		if got := f.askCall(losesToken); !got.Ok {
			t.Fatalf("call %+v", got)
		}
		dropAddress(loses)
		tasks, _ := f.callTasks()
		if len(tasks) != 1 {
			t.Fatalf("call emails %+v", tasks)
		}
		if result, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); err != nil || result.Outcome != outboundCallDropped || len(f.supportSends()) != 0 {
			t.Errorf("the address is gone: %+v %v", result, err)
		}
	})
}

// A send Brevo refuses is an error, which the scheduler tries again. The error
// names the status and nothing of Brevo's words, which can repeat the reader's
// address. A 2xx counts as sent whatever its body holds.
func TestOutboundCallEmailFailureIsTriedAgain(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.legacyLaunch("brevo-down")
		f.askCall(token)
		tasks, _ := f.callTasks()
		if len(tasks) != 1 {
			t.Fatalf("call emails %+v", tasks)
		}
		_, readerEmail, _ := model.GetNetworkAdminUserAuth(f.ctx, networkId)
		answers := []struct {
			status int
			body   string
		}{
			{http.StatusBadRequest, `{"code":"invalid_parameter","message":"replyTo ` + readerEmail + ` is not valid"}`},
			{http.StatusServiceUnavailable, `<html>` + readerEmail + `</html>`},
			{http.StatusCreated, `<html>` + readerEmail + `</html>`},
		}
		posts := 0
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			answer := answers[min(posts, len(answers)-1)]
			posts++
			w.WriteHeader(answer.status)
			_, _ = w.Write([]byte(answer.body))
		}))
		defer failing.Close()
		previous := brevoApiBaseUrl
		brevoApiBaseUrl = failing.URL
		defer func() { brevoApiBaseUrl = previous }()
		for _, want := range []string{"brevo call email: 400 Bad Request", "brevo call email: 503 Service Unavailable"} {
			if result, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); result != nil || err == nil || err.Error() != want {
				t.Errorf("a refused send: %+v %v, want %q", result, err, want)
			}
		}
		if result, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); err != nil || result.Outcome != outboundCallSent {
			t.Errorf("an accepted send: %+v %v", result, err)
		}
		canceled, cancel := context.WithCancel(f.ctx)
		cancel()
		stopped := session.NewLocalClientSession(canceled, "", nil)
		defer stopped.Cancel()
		route, ok := outboundCallRoute("")
		if !ok {
			t.Fatal("no route")
		}
		if err := brevoSendOutboundCall(stopped.Ctx, route, readerEmail, reengagement.NewOutboundCallMessage("", "")); err == nil || strings.Contains(err.Error(), readerEmail) {
			t.Errorf("a canceled send: %v", err)
		}
	})
}

// The answer and call routes spend the token endpoints' address budget: past
// it both are refused with a 429, for that address alone.
func TestOutboundAnswerRoutesAreRateLimited(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("flooded")
		// another stream's token: it is refused after the budget is spent on it
		other := outboundTestToken(t, networkId, onboarding.StepR2, false)
		flood, neighbor := f.visitor(), f.visitor()
		flood.ClientAddress, neighbor.ClientAddress = "198.51.100.7:4000", "203.0.113.7:4000"
		for i := range model.OnboardingTokenAddressLimit {
			var err error
			if i%2 == 0 {
				_, err = OnboardingAnswer(&OnboardingAnswerArgs{Token: other, Answer: reengagement.AnswerAgents}, flood)
			} else {
				_, err = OnboardingAnswerCall(&OnboardingAnswerCallArgs{Token: other}, flood)
			}
			if err != nil {
				t.Fatalf("call %d within the budget: %s", i, err)
			}
		}
		if _, err := OnboardingAnswer(&OnboardingAnswerArgs{Token: token, Answer: reengagement.AnswerAgents}, flood); err == nil || !strings.HasPrefix(err.Error(), "429 ") {
			t.Errorf("an answer past the budget: %v", err)
		}
		if _, err := OnboardingAnswerCall(&OnboardingAnswerCallArgs{Token: token}, flood); err == nil || !strings.HasPrefix(err.Error(), "429 ") {
			t.Errorf("a call past the budget: %v", err)
		}
		if _, err := OnboardingClick(&OnboardingClickArgs{Token: token}, flood); err == nil || !strings.HasPrefix(err.Error(), "429 ") {
			t.Errorf("a click past the same budget: %v", err)
		}
		f.requireNothingSaved(networkId, "a press past the budget")
		if got, err := OnboardingAnswer(&OnboardingAnswerArgs{Token: token, Answer: reengagement.AnswerAgents}, neighbor); err != nil || !got.Ok {
			t.Errorf("another address: %+v %v", got, err)
		}
	})
}

// The email's task runs in a worker as the API scheduled it. While the program
// is off it finishes and waits for a later run, a send Brevo refuses is put
// back, and once one is accepted nothing is left to run.
func TestOutboundCallEmailRunsInTheWorker(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		_, token := f.legacyLaunch("worker")
		if got := f.askCall(token); !got.Ok {
			t.Fatalf("call %+v", got)
		}
		settings := task.DefaultTaskWorkerSettings()
		settings.ClaimRegisteredTargetsOnly = true
		worker := task.NewTaskWorker(f.ctx, settings)
		defer worker.Close()
		target := task.NewTaskTargetWithPost(OutboundCallEmail, OutboundCallEmailPost)
		worker.AddTargets(target)
		// one run of the task, due now: how many finished, were put back, and
		// wait to run again
		run := func() (finished int, retried int, waiting int) {
			server.Tx(f.ctx, func(tx server.PgTx) {
				past := server.NowUtc().Add(-time.Minute)
				server.RaisePgResult(tx.Exec(f.ctx, `UPDATE pending_task SET run_at = $1, claim_time = $1, release_time = $1 WHERE function_name = $2`, past, target.TargetFunctionName()))
			})
			finishedIds, retriedIds, postIds, err := worker.EvalTasks(1)
			if err != nil || len(postIds) != 0 {
				t.Fatalf("run: %v, %d posts put back", err, len(postIds))
			}
			tasks, _ := f.callTasks()
			return len(finishedIds), len(retriedIds), len(tasks)
		}

		off := outboundTestConfig(outboundTeamTemplates()...)
		off.Enabled = false
		restore := model.Testing_SetReengagementConfig(off)
		for range 2 {
			if finished, retried, waiting := run(); finished != 1 || retried != 0 || waiting != 1 {
				t.Fatalf("while off: %d finished, %d put back, %d waiting", finished, retried, waiting)
			}
		}
		restore()

		previous := brevoApiBaseUrl
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
		defer failing.Close()
		brevoApiBaseUrl = failing.URL
		finished, retried, waiting := run()
		brevoApiBaseUrl = previous
		if finished != 0 || retried != 1 || waiting != 1 {
			t.Fatalf("Brevo down: %d finished, %d put back, %d waiting", finished, retried, waiting)
		}
		if sends := f.supportSends(); len(sends) != 0 {
			t.Fatalf("%d emails before a send was accepted", len(sends))
		}

		if finished, retried, waiting := run(); finished != 1 || retried != 0 || waiting != 0 {
			t.Fatalf("Brevo up: %d finished, %d put back, %d waiting", finished, retried, waiting)
		}
		if finished, _, _ := run(); finished != 0 {
			t.Error("the task ran again after its send")
		}
		// a second press after the send schedules nothing
		if got := f.askCall(token); !got.Ok {
			t.Errorf("a second press %+v", got)
		}
		if tasks, _ := f.callTasks(); len(tasks) != 0 {
			t.Errorf("%d call emails after a second press", len(tasks))
		}
		if sends := f.supportSends(); len(sends) != 1 {
			t.Errorf("%d emails to support, want one", len(sends))
		}
	})
}

// A stale tab, a link from another episode or a choice from the wrong version
// can neither change the answer nor request a call about another answer.
func TestOutboundLaunchRequiresTheDisplayedAnswer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newOutboundFixture(t, outboundTestConfig(outboundTeamTemplates()...))
		networkId, token := f.launched("displayed")
		legacy := outboundTestToken(t, networkId, onboarding.StepTm1, false)
		for _, answer := range reengagement.LaunchAnswers("") {
			if got := f.open(legacy, answer); !got.Ok || got.Answer != answer || got.AnswerVersion != "" || got.Locale != "" {
				t.Errorf("legacy %s %+v", answer, got)
			}
		}
		for _, link := range []OnboardingAnswerArgs{
			{Token: legacy, Answer: "bill"}, {Token: legacy, Answer: "labs"}, {Token: token, Answer: "files"},
		} {
			if f.open(link.Token, link.Answer).Error != "invalid" || f.press(link.Token, link.Answer).Error != "invalid" ||
				f.confirmCall(link.Token, link.Answer).Error != "invalid" {
				t.Errorf("choice from wrong version %s", link.Answer)
			}
		}
		if f.askCall(token).Error != "invalid" || f.confirmCall(token, "agents").Error != "invalid" {
			t.Fatal("caller had no saved answer")
		}
		f.requireNothingSaved(networkId, "invalid consent")
		if !f.press(token, "agents").Ok || !f.press(token, "bill").Ok || f.confirmCall(token, "agents").Error != "invalid" {
			t.Fatal("stale confirmation")
		}
		claims, err := onboarding.Parse(token, server.NowUtc())
		server.Raise(err)
		claims.TeamEpisode++
		stale, err := onboarding.NewToken(claims)
		server.Raise(err)
		if f.press(stale, "other").Error != "ended" || f.confirmCall(stale, "bill").Error != "ended" ||
			f.row(networkId).Reason != "bill" || len(f.events(networkId, model.EventReengageOutboundCallAsked)) != 0 {
			t.Fatal("changed episode")
		}
		if tasks, _ := f.callTasks(); len(tasks) != 0 {
			t.Fatal("scheduled an unconfirmed call")
		}
	})
}

// Only the explicitly configured mailbox can receive a labs reader's message,
// including when a worker retries after that mailbox has been withdrawn.
func TestOutboundLabsCallAndMailRequireHumanMailbox(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		cfg := outboundTestConfig(outboundTeamTemplates()...)
		f := newOutboundFixture(t, cfg)
		networkId, token := f.launched("private")
		if got := f.press(token, "labs"); !got.Ok || got.CallAvailable || got.FollowUp != "labs" {
			t.Fatalf("save with no mailbox %+v", got)
		}
		if f.confirmCall(token, "labs").Error != "unavailable" || len(f.events(networkId, model.EventReengageOutboundCallAsked)) != 0 {
			t.Fatal("accepted a request without a mailbox")
		}
		for _, address := range []string{"", "bad", "support@ur.io", "SUPPORT+tag@ur.io", "a@example.org,b@example.org"} {
			candidate := outboundTestConfig(outboundTeamTemplates()...)
			candidate.Outbound.HumanReplyTo = address
			if candidate.OutboundHumanMailbox() != "" {
				t.Errorf("accepted %q", address)
			}
			for _, template := range []string{reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply} {
				if candidate.OutboundStepState(template, "labs", server.NowUtc()).Live() {
					t.Errorf("selected %s with %q", template, address)
				}
			}
		}
		const human = "human@example.org"
		ready := outboundTestConfig(outboundTeamTemplates()...)
		ready.Outbound.HumanReplyTo = human
		restore := model.Testing_SetReengagementConfig(ready)
		if !f.press(token, "labs").CallAvailable || !f.confirmCall(token, "labs").Ok || !f.confirmCall(token, "labs").Ok {
			t.Fatal("no human route")
		}
		tasks, _ := f.callTasks()
		if len(tasks) != 1 || tasks[0].Answer != "labs" || tasks[0].AnswerVersion != onboarding.TeamAnswerVersion {
			t.Fatal("expected a single labs request")
		}
		restore()
		if got, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); err != nil || got.Outcome != outboundCallHeld {
			t.Fatalf("worker with mailbox removed %+v %v", got, err)
		}
		for _, template := range []string{reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply} {
			plan := &ReengagementSendPlan{
				Template: template, Variant: "labs", Locale: "en", ReplyTo: human,
				TemplateId: ready.Outbound.Brevo.Templates[template]["labs"]["en"],
			}
			if _, err := brevoSendReengagementTemplate(f.ctx, "reader@example.org", plan); err == nil {
				t.Errorf("sent %s after revocation", template)
			}
		}
		defer model.Testing_SetReengagementConfig(ready)()
		if got, err := outboundCallEmailAt(tasks[0], f.owner, server.NowUtc()); err != nil || got.Outcome != outboundCallSent {
			t.Fatalf("delivery %+v %v", got, err)
		}
		_, readerEmail, _ := model.GetNetworkAdminUserAuth(f.ctx, networkId)
		f.stateLock.Lock()
		defer f.stateLock.Unlock()
		if len(f.sends) != 2 {
			t.Fatalf("expected launch and request, got %d", len(f.sends))
		}
		request := f.sends[1]
		if request["to"].([]any)[0].(map[string]any)["email"] != human || request["replyTo"].(map[string]any)["email"] != readerEmail ||
			!strings.Contains(request["textContent"].(string), "Frontier labs taking our IP") {
			t.Fatal("call did not reach its designated mailbox with the reader's reply address")
		}
	})
}

// A parent default template and a configured support reply-to cannot stand
// in for either of the separate labs variants, even in a test send.
func TestOutboundLabsRequiresExactTemplateAtDispatch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		cfg := outboundTestConfig(outboundTeamTemplates()...)
		cfg.Outbound.HumanReplyTo = "human@example.org"
		f := newOutboundFixture(t, cfg)
		for _, template := range []string{reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply} {
			id := cfg.Outbound.Brevo.Templates[template]["labs"]["en"]
			plan := &ReengagementSendPlan{
				Template: template, Variant: "labs", Locale: "en", TemplateId: id,
				ReplyTo: "support@ur.io",
			}
			if _, err := brevoSendReengagementTemplate(f.ctx, "reader@example.org", plan); err != nil {
				t.Fatal(err)
			}
			plan.TemplateId++
			if _, err := brevoSendReengagementTemplate(f.ctx, "reader@example.org", plan); err == nil {
				t.Fatal("wrong template reached the mail provider")
			}
		}
		f.stateLock.Lock()
		defer f.stateLock.Unlock()
		if len(f.sends) != 2 {
			t.Fatalf("got %d sends", len(f.sends))
		}
		for _, send := range f.sends {
			if send["replyTo"].(map[string]any)["email"] != cfg.Outbound.HumanReplyTo {
				t.Fatal("ordinary reply address used for a labs email")
			}
		}
	})
}
