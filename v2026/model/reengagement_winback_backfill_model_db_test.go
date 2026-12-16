package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
)

// NetworkHadWinbackEpisode finds each record of a past W episode: the
// episode-started event of stream winback, a W1 send, or a row on stream
// winback; a lapsed episode's are not W's.
func TestNetworkHadWinbackEpisode(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		cooldownBefore := now.Add(-180 * 24 * time.Hour)

		none := server.NewId()
		if NetworkHadWinbackEpisode(ctx, none) {
			t.Fatal("a network with no record reads as having had W")
		}

		byRow := server.NewId()
		if !StartNetworkReengagement(ctx, &NetworkReengagement{
			NetworkId: byRow,
			Stream:    reengagement.StreamWinback,
			StartedAt: now,
			NextStep:  reengagement.StepW1,
		}, cooldownBefore, now) {
			t.Fatal("could not start the W row")
		}
		if !NetworkHadWinbackEpisode(ctx, byRow) {
			t.Fatal("a row on stream winback is not found")
		}

		byEvent := server.NewId()
		if err := AddOnboardingEvent(ctx, &OnboardingEvent{
			NetworkId:  byEvent,
			Name:       EventReengageEpisodeStarted,
			At:         now.Add(-60 * 24 * time.Hour),
			ReceivedAt: now,
			Props:      map[string]any{"stream": reengagement.StreamWinback},
		}); err != nil {
			t.Fatal(err)
		}
		if !NetworkHadWinbackEpisode(ctx, byEvent) {
			t.Fatal("a winback episode-started event is not found")
		}

		bySend := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			AddNetworkReengagementEmailInTx(tx, ctx, &NetworkReengagementEmail{
				MessageId:  "winback-backfill-test-" + bySend.String(),
				NetworkId:  bySend,
				Step:       reengagement.StepW1,
				Template:   reengagement.TemplateW1Winback,
				Variant:    reengagement.VariantDefault,
				TemplateId: 1,
				Locale:     "en",
				SentAt:     now.Add(-90 * 24 * time.Hour),
			})
		})
		if !NetworkHadWinbackEpisode(ctx, bySend) {
			t.Fatal("a W1 send is not found")
		}

		lapsed := server.NewId()
		if !StartNetworkReengagement(ctx, &NetworkReengagement{
			NetworkId: lapsed,
			Stream:    reengagement.StreamLapsed,
			StartedAt: now,
			NextStep:  reengagement.StepR1,
		}, cooldownBefore, now) {
			t.Fatal("could not start the lapsed row")
		}
		if err := AddOnboardingEvent(ctx, &OnboardingEvent{
			NetworkId:  lapsed,
			Name:       EventReengageEpisodeStarted,
			At:         now,
			ReceivedAt: now,
			Props:      map[string]any{"stream": reengagement.StreamLapsed},
		}); err != nil {
			t.Fatal(err)
		}
		if NetworkHadWinbackEpisode(ctx, lapsed) {
			t.Fatal("a lapsed episode reads as W")
		}
	})
}
