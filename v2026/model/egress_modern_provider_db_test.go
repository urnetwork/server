package model

import (
	"context"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Modern providers against the database: the evidence upsert, and that the
// evidence moves no provider across the passes in the order the taskworker
// runs them, while the dashboard counts, the provider status and the
// inspection say what it says.

// The stored row of the provider, nil without one.
func modernEvidenceTestRow(ctx context.Context, clientId server.Id) *ProviderModernEvidenceRecord {
	return getProviderModernEvidenceRecords(ctx, []server.Id{clientId})[clientId]
}

// Fails unless the stored row is want, times compared as instants.
func assertModernEvidenceTestRow(t testing.TB, where string, row *ProviderModernEvidenceRecord, want ProviderModernEvidenceRecord) {
	t.Helper()
	if row == nil {
		t.Fatalf("%s: no row", where)
	}
	if row.PostQuantum != want.PostQuantum ||
		row.KeyExchange != want.KeyExchange ||
		row.WindowResizable != want.WindowResizable ||
		row.MaxReceiveWindowByteCount != want.MaxReceiveWindowByteCount ||
		!row.MeasuredAt.Equal(want.MeasuredAt) ||
		!row.FirstMeasuredAt.Equal(want.FirstMeasuredAt) ||
		row.RunCount != want.RunCount {
		t.Fatalf("%s: row %+v, want %+v", where, *row, want)
	}
}

// The evidence of a session observed at observedAt with both capabilities as
// given.
func modernEvidenceTestEvidence(postQuantum bool, windowResizable bool, observedAt time.Time) ProviderModernEvidence {
	evidence := ProviderModernEvidence{
		E2eNegotiated:    true,
		KeyExchange:      "X25519",
		PostQuantum:      postQuantum,
		WindowAdvertised: windowResizable,
		ObservedAt:       observedAt,
	}
	if postQuantum {
		evidence.KeyExchange = "X25519MLKEM768"
	}
	if windowResizable {
		evidence.MaxReceiveWindowByteCount = 4 * 1024 * 1024
	}
	return evidence
}

// One row per provider keeps the latest observation: the first inserts it, a
// newer one replaces it and counts a run, a retried call changes nothing, an
// older one only moves first_measured_at earlier, a conflicting one at the
// same time keeps the less modern reading of each capability, and an
// inconsistent one is stored as the less modern reading. Evidence that
// observed nothing, or that is refused, writes nothing.
func TestRecordProviderModernEvidenceKeepsTheLatestObservation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId, other := server.NewId(), server.NewId()
		// the column's precision, so the read-back compares exactly
		base := server.NowUtc().Add(-time.Hour).Truncate(time.Microsecond)
		record := func(evidence ProviderModernEvidence) {
			t.Helper()
			connect.AssertEqual(t, RecordProviderModernEvidence(ctx, clientId, evidence), nil)
		}

		record(ProviderModernEvidence{E2eNegotiated: true, PostQuantum: true, WindowAdvertised: true})
		if row := modernEvidenceTestRow(ctx, clientId); row != nil {
			t.Fatalf("evidence that observed nothing wrote %+v", *row)
		}

		first := ProviderModernEvidence{E2eNegotiated: true, KeyExchange: "X25519", WindowAdvertised: true, MaxReceiveWindowByteCount: 2 * 1024 * 1024, ObservedAt: base}
		record(first)
		wantFirst := ProviderModernEvidenceRecord{KeyExchange: "X25519", WindowResizable: true, MaxReceiveWindowByteCount: 2 * 1024 * 1024, MeasuredAt: base, FirstMeasuredAt: base, RunCount: 1}
		assertModernEvidenceTestRow(t, "first", modernEvidenceTestRow(ctx, clientId), wantFirst)
		record(first)
		assertModernEvidenceTestRow(t, "retried", modernEvidenceTestRow(ctx, clientId), wantFirst)

		newer := modernEvidenceTestEvidence(true, true, base.Add(10*time.Minute))
		record(newer)
		wantNewer := ProviderModernEvidenceRecord{PostQuantum: true, KeyExchange: "X25519MLKEM768", WindowResizable: true, MaxReceiveWindowByteCount: 4 * 1024 * 1024, MeasuredAt: base.Add(10 * time.Minute), FirstMeasuredAt: base, RunCount: 2}
		assertModernEvidenceTestRow(t, "newer", modernEvidenceTestRow(ctx, clientId), wantNewer)
		connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRow(ctx, clientId), server.NowUtc()), ProviderModernOutcomeModern)

		// delayed behind the newer one
		record(ProviderModernEvidence{ObservedAt: base.Add(-30 * time.Minute)})
		wantOlder := wantNewer
		wantOlder.FirstMeasuredAt = base.Add(-30 * time.Minute)
		assertModernEvidenceTestRow(t, "older", modernEvidenceTestRow(ctx, clientId), wantOlder)

		// a different session observed at the same instant without
		// post-quantum and with a smaller window
		conflicting := ProviderModernEvidence{E2eNegotiated: true, KeyExchange: "X25519", WindowAdvertised: true, MaxReceiveWindowByteCount: 1024 * 1024, ObservedAt: base.Add(10 * time.Minute)}
		record(conflicting)
		wantConflicting := wantOlder
		wantConflicting.PostQuantum = false
		wantConflicting.KeyExchange = "X25519"
		wantConflicting.MaxReceiveWindowByteCount = 1024 * 1024
		assertModernEvidenceTestRow(t, "conflicting", modernEvidenceTestRow(ctx, clientId), wantConflicting)
		// the modern reading at the same instant again changes nothing
		record(newer)
		assertModernEvidenceTestRow(t, "modern again at the same instant", modernEvidenceTestRow(ctx, clientId), wantConflicting)

		// post-quantum needs an end-to-end session, and a window needs the
		// provider to advertise one
		record(ProviderModernEvidence{KeyExchange: "X25519MLKEM768", PostQuantum: true, MaxReceiveWindowByteCount: 8 * 1024 * 1024, ObservedAt: base.Add(20 * time.Minute)})
		assertModernEvidenceTestRow(t, "inconsistent", modernEvidenceTestRow(ctx, clientId), ProviderModernEvidenceRecord{
			MeasuredAt:      base.Add(20 * time.Minute),
			FirstMeasuredAt: base.Add(-30 * time.Minute),
			RunCount:        3,
		})
		connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRow(ctx, clientId), server.NowUtc()), ProviderModernOutcomeNotPostQuantum)

		// refused evidence writes nothing, for this provider or another
		future := modernEvidenceTestEvidence(true, true, server.NowUtc().Add(time.Hour))
		if RecordProviderModernEvidence(ctx, clientId, future) == nil || RecordProviderModernEvidence(ctx, other, future) == nil {
			t.Fatal("evidence observed an hour ahead was accepted")
		}
		connect.AssertEqual(t, modernEvidenceTestRow(ctx, clientId).RunCount, 3)
		if row := modernEvidenceTestRow(ctx, other); row != nil {
			t.Fatalf("refused evidence wrote %+v", *row)
		}

		// the fleet read holds every row, a scoped one only its own
		record(newer)
		connect.AssertEqual(t, RecordProviderModernEvidence(ctx, other, modernEvidenceTestEvidence(false, false, base)), nil)
		connect.AssertEqual(t, len(getProviderModernEvidenceRecords(ctx, nil)), 2)
		connect.AssertEqual(t, len(getProviderModernEvidenceRecords(ctx, []server.Id{other, server.NewId()})), 1)
		connect.AssertEqual(t, len(getProviderModernEvidenceRecords(ctx, []server.Id{})), 0)
	})
}

// The evidence is no bucket rule: a provider the probe has not shown to be
// modern keeps its place in Quality, Speed and Online, the location counts and
// the native samples at every pass. The dashboard counts, the provider status
// and the inspection say that it is not modern, and evidence of both
// capabilities changes that at the next pass. provider.yml still carries the
// switch of the removed modern provider gate, set to true, which does nothing.
func TestModernEvidenceMovesNoProviderAcrossThePasses(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		config := map[string]any{}
		if resource, err := server.Config.SimpleResource(providerConfigResourceName); err == nil && resource != nil {
			parsed, err := resource.ParseE()
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range parsed {
				config[key] = value
			}
		}
		config["quality_speed_requires_modern_provider"] = true
		encoded, err := yaml.Marshal(config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(server.Config.PushSimpleResource(providerConfigResourceName, encoded))
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")

		modern := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, modern, city, 0, "us")
		legacy := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, legacy, city, 0, "us")
		unmeasured := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestProbed(ctx, unmeasured, city, 0, "us")
		// the fixture's providers are modern; these two are not
		egressTestForgetModernEvidence(ctx, legacy.clientId, unmeasured.clientId)
		observedAt := server.NowUtc().Add(-time.Minute)
		connect.AssertEqual(t, RecordProviderModernEvidence(ctx, modern.clientId, modernEvidenceTestEvidence(true, true, observedAt)), nil)
		connect.AssertEqual(t, RecordProviderModernEvidence(ctx, legacy.clientId, modernEvidenceTestEvidence(false, false, observedAt)), nil)
		all := []*egressTestProvider{modern, legacy, unmeasured}

		assertPlaces := func(phase string, outcomeCounts map[string]int64) {
			t.Helper()
			counts := CountProviderEgress(ctx)
			wantModern := newProviderModernCounts()
			for _, bucket := range ProviderEgressBuckets {
				total := int64(0)
				for _, count := range counts.BucketIndexCounts[bucket] {
					total += count
				}
				if total != 3 {
					t.Errorf("%s: %s counts %d providers, want 3", phase, bucket, total)
				}
				for outcome, count := range outcomeCounts {
					wantModern[bucket][outcome] = count
				}
			}
			connect.AssertEqual(t, counts.ModernCounts, wantModern)
			for _, rankMode := range []RankMode{RankModeQuality, RankModeSpeed} {
				clientScores := egressTestCachedScores(ctx, t, city, rankMode, false)
				for _, provider := range all {
					if score := clientScores[provider.clientId]; score == nil || !score.PassesMinimums[rankMode] {
						t.Errorf("%s, %s: a provider left the native sample", phase, rankMode)
					}
				}
			}
			connect.AssertEqual(t, egressTestLocationCount(ctx, t, city), 3)
		}
		statusReason := func(provider *egressTestProvider) string {
			t.Helper()
			statuses := GetProviderStatuses(ctx, provider.networkId, []server.Id{provider.clientId})
			if len(statuses) != 1 {
				t.Fatalf("statuses %+v, want one", statuses)
			}
			return statuses[0].Reason
		}

		egressTestPasses(ctx, t)
		assertPlaces("first pass", map[string]int64{
			ProviderModernOutcomeModern:         1,
			ProviderModernOutcomeNotPostQuantum: 1,
			ProviderModernOutcomeNoEvidence:     1,
		})
		connect.AssertEqual(t, statusReason(legacy), ProviderStatusReasonNotModern)
		inspection := InspectProviderEgress(ctx, legacy.clientId)
		if inspection.ModernEvidence == nil || inspection.ModernOutcome != ProviderModernOutcomeNotPostQuantum || inspection.Reason != "" || !inspection.Quality || !inspection.Speed || !inspection.Online {
			t.Fatalf("inspection %+v, want the evidence, its outcome and every bucket", inspection)
		}
		inspection = InspectProviderEgress(ctx, unmeasured.clientId)
		if inspection.ModernEvidence != nil || inspection.ModernOutcome != ProviderModernOutcomeNoEvidence || !inspection.Quality {
			t.Fatalf("inspection of the unmeasured provider %+v, want no evidence and its buckets", inspection)
		}

		// evidence of both capabilities
		connect.AssertEqual(t, RecordProviderModernEvidence(ctx, legacy.clientId, modernEvidenceTestEvidence(true, true, server.NowUtc())), nil)
		egressTestPasses(ctx, t)
		assertPlaces("after the update", map[string]int64{
			ProviderModernOutcomeModern:     2,
			ProviderModernOutcomeNoEvidence: 1,
		})
		if reason := statusReason(legacy); reason == ProviderStatusReasonNotModern {
			t.Errorf("an updated provider is still told %s", reason)
		}
	})
}
