package model

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
)

// Whatever goes wrong with a country check once its turn is submitted, the turn is
// stored and counted as without the check, within the step's bound, and the loss
// is counted: the check shares nothing with the turn's transaction.
func TestCountryCheckFaultCostsOnlyThePair(t *testing.T) {
	const table = providerEgressCountryTrialTallyTable
	for _, c := range []struct {
		name  string
		fault func(t testing.TB, ctx context.Context, at time.Time) (repair func())
	}{
		{name: "no partition holds the day", fault: func(t testing.TB, ctx context.Context, at time.Time) func() {
			countryCheckTestExec(ctx, `ALTER TABLE `+table+` DETACH PARTITION `+countryCheckTestTrialLeaf(at))
			return nil
		}},
		{name: "neither table has the day", fault: func(t testing.TB, ctx context.Context, at time.Time) func() {
			testEgressHistoryCutover(t, ctx, server.NowUtc())
			countryCheckTestExec(ctx, `ALTER TABLE `+table+` DETACH PARTITION `+countryCheckTestTrialLeaf(at))
			countryCheckTestExec(ctx, `ALTER TABLE `+providerEgressHealthHistoryTable+` DETACH PARTITION `+testEgressHistoryLeafName(at))
			countryCheckTestExec(ctx, `DROP TABLE `+testEgressHistoryLeafName(at))
			return nil
		}},
		{name: "a constraint refuses the row", fault: func(t testing.TB, ctx context.Context, at time.Time) func() {
			countryCheckTestExec(ctx, `ALTER TABLE `+table+` ADD CONSTRAINT country_check_test CHECK (load_count < 0) NOT VALID`)
			return nil
		}},
		{name: "the table is missing", fault: func(t testing.TB, ctx context.Context, at time.Time) func() {
			countryCheckTestExec(ctx, `ALTER TABLE `+table+` RENAME TO country_check_test_gone`)
			return nil
		}},
		{name: "the table is locked", fault: func(t testing.TB, ctx context.Context, at time.Time) func() {
			release, done := holdGoneKeyHistoryTestLock(t, ctx, `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`)
			return func() {
				close(release)
				<-done
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				ctx := t.Context()
				at := server.NowUtc().Truncate(time.Microsecond).Add(-time.Minute)
				if _, err := providerEgressCountryTrialPartitionFamily.EnsureRangeFor(ctx, at); err != nil {
					t.Fatal(err)
				}
				without, with := server.NewId(), server.NewId()
				for _, clientId := range []server.Id{without, with} {
					Testing_CreateDevice(ctx, server.NewId(), server.NewId(), clientId, "", "")
				}
				repair := c.fault(t, ctx, at)
				failures := testutil.ToFloat64(providerEgressCountryCheckStepFailuresTotal.WithLabelValues(ProviderEgressCountryCheckStepPair))
				plain := countryTrialDbTestStore(t, without, at, time.Time{}, true, "", false, "")
				startTime := time.Now()
				checked := countryTrialDbTestStore(t, with, at, time.Time{}, true, "de-site", false, "de")
				elapsed := time.Since(startTime)
				if repair != nil {
					repair()
				}
				if !checked.Stored || checked != plain {
					t.Fatalf("stored %+v with a check and %+v without", checked, plain)
				}
				if bound := DefaultProviderEgressCountryCheckSettings().StepTimeout + 3*time.Second; bound < elapsed {
					t.Fatalf("the turn's store took %s", elapsed)
				}
				counts := GetAllProviderEgressHealthCounts(ctx)
				if counts[with].Total != 1 || counts[with].OKCount != 1 || counts[without].Total != 1 || counts[without].OKCount != 1 {
					t.Fatalf("counted %+v with a check and %+v without", counts[with], counts[without])
				}
				if lost := testutil.ToFloat64(providerEgressCountryCheckStepFailuresTotal.WithLabelValues(ProviderEgressCountryCheckStepPair)) - failures; lost != 1 {
					t.Fatalf("%v lost pairs were counted, want 1", lost)
				}
			})
		})
	}
}

// Marking the turns of a claim is bounded: a history that does not answer leaves
// them without a check, and the claim as it was. A claim with no provider of a
// country that has a site on trial asks nothing, so the lock does not hold it.
func TestCountryCheckTurnsAreMarkedWithinABound(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		settings := &ProviderEgressCountryCheckSettings{StepTimeout: 500 * time.Millisecond, RepeatAge: 15 * time.Minute}
		claim := func() []ProviderUrlProbeDue {
			return []ProviderUrlProbeDue{{ClientId: server.NewId(), CountryCode: "de"}, {ClientId: server.NewId(), CountryCode: "fr"}}
		}
		release, done := holdGoneKeyHistoryTestLock(t, ctx, `LOCK TABLE `+providerEgressHealthHistoryTable+` IN ACCESS EXCLUSIVE MODE`)
		counter := providerEgressCountryCheckStepFailuresTotal.WithLabelValues(ProviderEgressCountryCheckStepTurns)
		for _, c := range []struct {
			countries map[string]bool
			failures  float64
			least     time.Duration
		}{
			{countries: map[string]bool{"de": true}, failures: 1, least: settings.StepTimeout},
			{countries: map[string]bool{"at": true}},
			{countries: nil},
		} {
			failures := testutil.ToFloat64(counter)
			providers := claim()
			before := []ProviderUrlProbeDue{providers[0], providers[1]}
			startTime := time.Now()
			MarkProviderUrlProbeCountryCheckTurns(ctx, now, providers, c.countries, settings)
			elapsed := time.Since(startTime)
			if elapsed < c.least || settings.StepTimeout+3*time.Second < elapsed {
				t.Errorf("%v: took %s", c.countries, elapsed)
			}
			if got := testutil.ToFloat64(counter) - failures; got != c.failures {
				t.Errorf("%v: %v failures counted, want %v", c.countries, got, c.failures)
			}
			for i := range providers {
				if providers[i].CountryCheck || providers[i].ClientId != before[i].ClientId {
					t.Errorf("%v: turn %d is %+v, was %+v", c.countries, i, providers[i], before[i])
				}
			}
		}
		close(release)
		<-done
		providers := claim()
		MarkProviderUrlProbeCountryCheckTurns(ctx, now, providers, map[string]bool{"de": true}, settings)
		if !providers[0].CountryCheck || providers[1].CountryCheck {
			t.Errorf("with the history back, marked %t and %t, want the first alone", providers[0].CountryCheck, providers[1].CountryCheck)
		}
	})
}

func countryCheckTestExec(ctx context.Context, sql string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, sql))
	})
}

func countryCheckTestTrialLeaf(at time.Time) string {
	family := providerEgressCountryTrialPartitionFamily
	return family.LeafName(providerEgressCountryTrialTallyTable, family.RangeAt(at))
}
