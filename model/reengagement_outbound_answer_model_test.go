package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// reengagement.yml's `outbound.call` lays its values over the call invite's
// defaults, and the support inbox is the stream's reply-to unless it is named.
func TestOutboundCallSettingsLayTheConfig(t *testing.T) {
	// no onboarding.yml, so the program's own reply-to is its default
	restore := Testing_SetOnboardingConfig(&OnboardingConfig{})
	defer restore()
	cfg := NewReengagementConfigForTest(&ReengagementConfig{})
	if got, want := *cfg.OutboundSettings().Call, *reengagement.DefaultOutboundCallSettings(); got != want {
		t.Errorf("defaults %+v, want %+v", got, want)
	}
	if got := cfg.EffectiveOutboundSupportEmail(); got != "support@ur.io" {
		t.Errorf("the default inbox is %q", got)
	}
	cfg = NewReengagementConfigForTest(&ReengagementConfig{Outbound: ReengagementOutboundConfig{
		Brevo: OnboardingBrevoConfig{ReplyTo: "replies@site.example"},
		Call:  ReengagementOutboundCallConfig{SenderName: " A reader via URnetwork ", SenderEmail: "sender@site.example", HoldWaitMinutes: 5, MaxAgeDays: 3},
	}})
	if got, want := *cfg.OutboundSettings().Call, (reengagement.OutboundCallSettings{SenderName: "A reader via URnetwork", SenderEmail: "sender@site.example", HoldWait: 5 * time.Minute, MaxAge: 3 * 24 * time.Hour}); got != want {
		t.Errorf("configured %+v, want %+v", got, want)
	}
	if got := cfg.EffectiveOutboundSupportEmail(); got != "replies@site.example" {
		t.Errorf("the stream's reply-to as the inbox: %q", got)
	}
	cfg = NewReengagementConfigForTest(&ReengagementConfig{Outbound: ReengagementOutboundConfig{
		Brevo: OnboardingBrevoConfig{ReplyTo: "replies@site.example"},
		Call:  ReengagementOutboundCallConfig{SupportEmail: "inbox@site.example", SenderName: "  ", HoldWaitMinutes: -1, MaxAgeDays: -1},
	}})
	if got, want := *cfg.OutboundSettings().Call, *reengagement.DefaultOutboundCallSettings(); got.SupportEmail != "inbox@site.example" || got.SenderName != want.SenderName || got.HoldWait != want.HoldWait || got.MaxAge != want.MaxAge {
		t.Errorf("a blank name and negative times keep the defaults: %+v", got)
	}
	if got := cfg.EffectiveOutboundSupportEmail(); got != "inbox@site.example" {
		t.Errorf("a named inbox: %q", got)
	}
}

// The answer page's two presses on the store: which episodes take them, the
// event each writes with its episode's experiment and arm, and the yes counted
// once a campaign. A new Team episode, a later campaign, takes a yes of its
// own.
func TestOutboundAnswerPageStore(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "synthetic-outbound-answer-"+networkId.String(), server.NewId())
		start := func(stream string, nextStep string, startedAt time.Time) {
			ExitNetworkReengagement(ctx, networkId, reengagement.ExitDone, now)
			if !StartNetworkReengagement(ctx, &NetworkReengagement{
				NetworkId: networkId, Stream: stream, StartedAt: startedAt, NextStep: nextStep,
				Platform: "macos", ExperimentId: "outbound_team_test", Variant: "control",
			}, now.Add(time.Hour), now) {
				t.Fatal("start", stream, nextStep)
			}
		}
		ask := func(at time.Time) (yes *OutboundCallYes, refusal string) {
			server.Tx(ctx, func(tx server.PgTx) {
				yes, refusal = AddNetworkOutboundCallInTx(tx, ctx, &onboarding.TokenClaims{NetworkId: networkId}, "", at)
			}, server.TxReadCommitted)
			return
		}
		events := func(name string) (out []*OnboardingEvent) {
			for _, event := range ListOnboardingEvents(ctx, networkId, 500) {
				if event.Name == name {
					out = append(out, event)
				}
			}
			return
		}

		if SetNetworkOutboundAnswer(ctx, networkId, reengagement.AnswerAgents, now) {
			t.Error("a network with no episode took an answer")
		}
		if _, refusal := ask(now); refusal != OutboundCallEnded {
			t.Errorf("a network with no episode: %q", refusal)
		}
		for step, taken := range map[string]bool{
			reengagement.StepTeamLaunch:     false,
			reengagement.StepTeamFollow:     true,
			reengagement.StepTeamReply:      true,
			reengagement.StepRelaunchBurner: false,
			reengagement.StepRelaunchBot:    false,
		} {
			start(reengagement.StreamOutbound, step, now.Add(-time.Hour))
			if saved := SetNetworkOutboundAnswer(ctx, networkId, reengagement.AnswerAgents, now); saved != taken {
				t.Errorf("waiting on %s: answer saved %t, want %t", step, saved, taken)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_onboarding_event WHERE network_id = $1`, networkId))
			})
			if _, refusal := ask(now); (refusal == "") != taken {
				t.Errorf("waiting on %s: call refused with %q, want taken %t", step, refusal, taken)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_onboarding_event WHERE network_id = $1`, networkId))
			})
		}

		// the same answer from a saved reason of another kind is a first answer
		start(reengagement.StreamOutbound, reengagement.StepTeamFollow, now.Add(-time.Hour))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_reengagement SET reason = 'stopped' WHERE network_id = $1`, networkId))
		})
		if !SetNetworkOutboundAnswer(ctx, networkId, reengagement.AnswerDomain, now) {
			t.Fatal("the answer was not saved")
		}
		saved := events(EventReengageOutboundAnswerSaved)
		if len(saved) != 1 || saved[0].Props["answer"] != "domain" || saved[0].Props["follow_up"] != "dev" || saved[0].Props["flow_step"] != "tm1" || saved[0].Props["changed"] != nil {
			t.Fatalf("first answer %+v", saved)
		}
		if saved[0].Platform != "macos" || saved[0].Experiment != "outbound_team_test" || saved[0].Variant != "control" || saved[0].Tier != "" || saved[0].Locale != "" || saved[0].Session != "" {
			t.Errorf("the event carries more or less than the episode's: %+v", saved[0])
		}

		// once a campaign
		first, refusal := ask(now.Add(time.Minute))
		if refusal != "" || !first.New || first.Answer != reengagement.AnswerDomain || first.Episode != GetNetworkReengagement(ctx, networkId).Episode {
			t.Fatalf("first yes %+v %q", first, refusal)
		}
		if second, refusal := ask(now.Add(2 * time.Minute)); refusal != "" || second.New || second.Episode != first.Episode {
			t.Errorf("second yes %+v %q", second, refusal)
		}
		asked := events(EventReengageOutboundCallAsked)
		if len(asked) != 1 || asked[0].Props["answer"] != "domain" || asked[0].Props["flow_step"] != "tm1" || asked[0].Experiment != "outbound_team_test" {
			t.Errorf("call events %+v", asked)
		}
		start(reengagement.StreamOutbound, reengagement.StepTeamFollow, now.Add(3*time.Minute))
		if later, refusal := ask(now.Add(4 * time.Minute)); refusal != "" || !later.New || later.Answer != "" || later.Episode == first.Episode {
			t.Errorf("a later campaign's yes %+v %q", later, refusal)
		}
	})
}

// The address support replies to is the admin's login when it is an email, in
// its normal form. A phone login, no login, and a network that is gone have
// none.
func TestOutboundReaderEmail(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := func(userAuth *string) server.Id {
			networkId, userId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, "synthetic-outbound-reader-"+networkId.String(), userId)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = $2 WHERE user_id = $1`, userId, userAuth))
			})
			return networkId
		}
		mixedCase, phone := "Reader@Site.Example", "+14155550100"
		if got := GetOutboundReaderEmail(ctx, network(&mixedCase)); got != "reader@site.example" {
			t.Errorf("an email login: %q", got)
		}
		if got := GetOutboundReaderEmail(ctx, network(&phone)); got != "" {
			t.Errorf("a phone login: %q", got)
		}
		if got := GetOutboundReaderEmail(ctx, network(nil)); got != "" {
			t.Errorf("no login: %q", got)
		}
		if got := GetOutboundReaderEmail(ctx, server.NewId()); got != "" {
			t.Errorf("no network: %q", got)
		}
	})
}
