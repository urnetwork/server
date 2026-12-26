package model

// What the mail programs keep of a reader's country (mail_outcomes.go): the
// mail policy's outcomes and the price tier, never the country or a zone
// (owner, 2026-12-10: "Rule outcomes only").

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// The replacement reads a kept country (server.MailCountryOutcomes) as a
// sign-up reads its address's country (MailOutcomesForCountry): the default
// mail policy's lists, Canada among the evidence countries, and pro.yml's
// tiers.
func TestMailCountryOutcomesMatchTheDefaultPolicy(t *testing.T) {
	policy := onboarding.DefaultMailPolicy()
	if !slices.Equal(server.MailPolicyOutcomesNoMarketingCountries, policy.NoMarketingCountries) {
		t.Errorf("no-marketing countries %v, the policy's %v", server.MailPolicyOutcomesNoMarketingCountries, policy.NoMarketingCountries)
	}
	if !slices.Equal(server.MailPolicyOutcomesNoOfferCountries, policy.NoOfferCountries) {
		t.Errorf("no-offer countries %v, the policy's %v", server.MailPolicyOutcomesNoOfferCountries, policy.NoOfferCountries)
	}
	if !slices.Equal(server.MailPolicyOutcomesEvidenceCountries, policy.EvidenceCountries) {
		t.Errorf("evidence countries %v, the policy's %v", server.MailPolicyOutcomesEvidenceCountries, policy.EvidenceCountries)
	}
	for _, country := range []string{"US", "CA", "DE", "GB", "CH", "IN", "BR", "JP", "MX", "IR", "CN", "RU", "KP", "SY", "ZZ"} {
		noMarketing, noOffer, evidenceNeeded, tier, ok := server.MailCountryOutcomes(country)
		want := policy.Outcomes(country)
		if !ok || want == nil || noMarketing != want.NoMarketing || noOffer != want.NoOffer || evidenceNeeded != want.EvidenceNeeded {
			t.Errorf("%s: (%t, %t, %t, %t), the policy's %+v", country, noMarketing, noOffer, evidenceNeeded, ok, want)
		}
		if wantTier := Pro().PriceTierForCountry(country).Name; tier != wantTier {
			t.Errorf("%s: tier %q, pro.yml's %q", country, tier, wantTier)
		}
	}
}

// A row the release before wrote, with a country and no outcomes, is read
// from its country; what a row kept stands; no country is no outcome.
func TestLegacyMailOutcomes(t *testing.T) {
	canada, canadaTier := MailOutcomesForCountry("CA")
	if canada == nil || !canada.EvidenceNeeded || canada.NoMarketing || canadaTier == "" {
		t.Fatalf("Canada: %+v %q", canada, canadaTier)
	}
	if outcomes, tier := legacyMailOutcomes(nil, "", "ca"); !reflect.DeepEqual(outcomes, canada) || tier != canadaTier {
		t.Errorf("a Canadian row of the release before: %+v %q", outcomes, tier)
	}
	kept := &onboarding.MailOutcomes{NoMarketing: true}
	if outcomes, tier := legacyMailOutcomes(kept, "regional", "CA"); outcomes != kept || tier != "regional" {
		t.Errorf("kept outcomes replaced: %+v %q", outcomes, tier)
	}
	if outcomes, tier := legacyMailOutcomes(nil, "", ""); outcomes != nil || tier != "" {
		t.Errorf("no country: %+v %q", outcomes, tier)
	}
	if outcomes, tier := MailOutcomesForCountry("USA"); outcomes != nil || tier != "" {
		t.Errorf("no country: %+v %q", outcomes, tier)
	}
}

// A sign-up row and an episode keep the outcomes and the tier, and no
// country or zone; NULL outcomes read as unknown; a row of the release
// before is read from its country; an episode reopened with unknown outcomes
// keeps the earlier episode's.
func TestNetworkMailOutcomesKeepNoPlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}
		place := func(table string, networkId server.Id) (country string, timeZone string) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT country, time_zone FROM `+table+` WHERE network_id = $1`, networkId).Scan(&country, &timeZone))
			})
			return
		}
		germany, germanyTier := MailOutcomesForCountry("DE")

		// a sign-up whose address was in Germany
		signupId := server.NewId()
		if !CreateNetworkOnboarding(ctx, &NetworkOnboarding{NetworkId: signupId, CreatedAt: now, Email: true, Outcomes: germany, PriceTier: germanyTier}) {
			t.Fatal("the sign-up row was not created")
		}
		if row := GetNetworkOnboarding(ctx, signupId); row == nil || !reflect.DeepEqual(row.Outcomes, germany) || row.PriceTier != germanyTier {
			t.Fatalf("the sign-up row read %+v", row)
		}
		if country, timeZone := place("network_onboarding", signupId); country != "" || timeZone != "" {
			t.Errorf("the sign-up row kept %q %q", country, timeZone)
		}

		// a sign-up whose address's country was unknown
		unknownId := server.NewId()
		if !CreateNetworkOnboarding(ctx, &NetworkOnboarding{NetworkId: unknownId, CreatedAt: now, Email: true}) {
			t.Fatal("the unknown sign-up row was not created")
		}
		if row := GetNetworkOnboarding(ctx, unknownId); row == nil || row.Outcomes != nil || row.PriceTier != "" {
			t.Fatalf("the unknown sign-up row read %+v", row)
		}

		// a sign-up the release before kept, in Canada
		legacyId := server.NewId()
		exec(`INSERT INTO network_onboarding (network_id, created_at, email, country, time_zone) VALUES ($1, $2, true, 'CA', 'America/Toronto')`, legacyId, now)
		canada, canadaTier := MailOutcomesForCountry("CA")
		if row := GetNetworkOnboarding(ctx, legacyId); row == nil || !reflect.DeepEqual(row.Outcomes, canada) || row.PriceTier != canadaTier || !row.Outcomes.EvidenceNeeded {
			t.Fatalf("the release before's sign-up row read %+v", row)
		}

		// an episode keeps a copy of the outcomes
		episodeId := server.NewId()
		started := StartNetworkReengagement(ctx, &NetworkReengagement{
			NetworkId: episodeId, Stream: "lapsed", StartedAt: now, Outcomes: germany, PriceTier: germanyTier, NextStep: "r1", NextSendAt: &now,
		}, now.Add(-90*24*time.Hour), now)
		if !started {
			t.Fatal("the episode did not start")
		}
		if row := GetNetworkReengagement(ctx, episodeId); row == nil || !reflect.DeepEqual(row.Outcomes, germany) || row.PriceTier != germanyTier {
			t.Fatalf("the episode read %+v", row)
		}
		if country, timeZone := place("network_reengagement", episodeId); country != "" || timeZone != "" {
			t.Errorf("the episode kept %q %q", country, timeZone)
		}
		// the next episode, whose sources no longer name a country, keeps
		// the earlier outcomes
		exec(`UPDATE network_reengagement SET exit_reason = 'done', exited_at = $2, started_at = $3 WHERE network_id = $1`, episodeId, now, now.Add(-400*24*time.Hour))
		later := now.Add(time.Hour)
		if !StartNetworkReengagement(ctx, &NetworkReengagement{NetworkId: episodeId, Stream: "lapsed", StartedAt: later, NextStep: "r1", NextSendAt: &later}, now.Add(-90*24*time.Hour), later) {
			t.Fatal("the next episode did not start")
		}
		if row := GetNetworkReengagement(ctx, episodeId); row == nil || row.Episode != 2 || !reflect.DeepEqual(row.Outcomes, germany) || row.PriceTier != germanyTier {
			t.Fatalf("the next episode read %+v", row)
		}
	})
}
