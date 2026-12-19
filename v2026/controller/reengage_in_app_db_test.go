package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

// The welcome-back sheet's answers through POST /client/events: stored as the
// apps' reengage.reason.submitted, stamped with the reminder test's arm, and
// routed as the R2 email's one-tap answers are (applyReengagementAnswer), on
// a network with an episode; a network without one keeps only the event.
func TestClientEventsRouteTheWelcomeBackAnswerAsAnR2Answer(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{})()
		defer model.Testing_SetReengagementConfig(reengageReminderTestConfig())()
		now := server.NowUtc()
		s := model.Reengagement().ScheduleValue()

		open := func(name string) (server.Id, *session.ClientSession) {
			networkId := server.NewId()
			userId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
			return networkId, clientSession
		}
		startEpisode := func(networkId server.Id) {
			lastConnect := now.Add(-31 * 24 * time.Hour)
			outcomes, tier := model.MailOutcomesForCountry("US")
			row := &model.NetworkReengagement{
				NetworkId: networkId, Stream: reengagement.StreamLapsed, StartedAt: now.Add(-time.Hour),
				LastConnectAt: &lastConnect, Outcomes: outcomes, PriceTier: tier, NextStep: reengagement.StepR2, NextSendAt: &now,
			}
			if !model.StartNetworkReengagement(ctx, row, now.Add(-time.Duration(s.CooldownDays)*24*time.Hour), now) {
				t.Fatal("episode fixture")
			}
		}
		send := func(clientSession *session.ClientSession, reason string) {
			result, err := ClientEventsSend(&ClientEventsSendArgs{Events: []*ClientEvent{{
				Name:     model.EventReengageReasonSubmitted,
				Platform: "android",
				Props:    map[string]any{"reason": reason, "surface": "welcome_back"},
			}}}, clientSession)
			if err != nil || result.Accepted != 1 || len(result.Rejected) != 0 {
				t.Fatalf("send %s: %+v %v", reason, result, err)
			}
		}

		// "I switched to another VPN": the episode ends answered and the
		// network leaves marketing, as R2's button does
		switchedId, switchedSession := open("synthetic-reengage-switched")
		startEpisode(switchedId)
		send(switchedSession, reengagement.ReasonSwitched)
		row := model.GetNetworkReengagement(ctx, switchedId)
		if row == nil || row.Reason != reengagement.ReasonSwitched || row.ExitReason != reengagement.ExitAnswered {
			t.Fatalf("switched row %+v", row)
		}
		if state := model.GetNetworkMailState(ctx, switchedId); state.SuppressedAt == nil || state.SuppressedReason != reengagement.SuppressSwitched {
			t.Fatalf("switched mail state %+v", state)
		}

		// "It was too slow": answered, and on the fix follow-up list
		slowId, slowSession := open("synthetic-reengage-slow")
		startEpisode(slowId)
		send(slowSession, reengagement.ReasonSlow)
		row = model.GetNetworkReengagement(ctx, slowId)
		if row == nil || row.ExitReason != reengagement.ExitAnswered || row.FixReason != reengagement.ReasonSlow {
			t.Fatalf("slow row %+v", row)
		}

		// no episode: only the event, nothing suppressed
		plainId, plainSession := open("synthetic-reengage-no-episode")
		send(plainSession, reengagement.ReasonSwitched)
		if model.GetNetworkReengagement(ctx, plainId) != nil {
			t.Fatal("an answer opened an episode")
		}
		if state := model.GetNetworkMailState(ctx, plainId); state.SuppressedAt != nil {
			t.Fatalf("no-episode mail state %+v", state)
		}
		if !model.HasOnboardingEvent(ctx, plainId, model.EventReengageReasonSubmitted) {
			t.Fatal("the answer was not stored")
		}
	})
}
