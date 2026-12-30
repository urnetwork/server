package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Modern providers (egress_modern_provider.go), pure: the outcome a
// provider's evidence gives, that it moves no provider in or out of a bucket,
// the counts of each bucket's members by it, the evidence the ingest refuses
// and the provider status.

// A fixed evaluation time, so no test reads the clock.
var modernEvidenceTestNow = time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)

// An evidence row last measured age before modernEvidenceTestNow.
func modernEvidenceTestRecord(postQuantum bool, windowResizable bool, age time.Duration) *ProviderModernEvidenceRecord {
	record := &ProviderModernEvidenceRecord{
		PostQuantum:     postQuantum,
		KeyExchange:     "X25519",
		WindowResizable: windowResizable,
		MeasuredAt:      modernEvidenceTestNow.Add(-age),
		FirstMeasuredAt: modernEvidenceTestNow.Add(-age - time.Hour),
		RunCount:        3,
	}
	if postQuantum {
		record.KeyExchange = "X25519MLKEM768"
	}
	if windowResizable {
		record.MaxReceiveWindowByteCount = 4 * 1024 * 1024
	}
	return record
}

// A pass's loaded evidence: every provider of clientIdRecords has five URL
// successes of five within the hour, so the URL ratio admits it to Quality
// and Speed, and the given evidence row, nil for none. No URL-success guard
// is set, so that rule applies nowhere.
func modernEvidenceTestFilter(clientIdRecords map[server.Id]*ProviderModernEvidenceRecord) providerCountFilter {
	filter := providerCountFilter{
		now:                     modernEvidenceTestNow,
		arinRisk:                map[server.Id]bool{},
		arinNonQuality:          map[server.Id]bool{},
		reliabilityFailed:       map[server.Id]bool{},
		tlsAuthenticationFailed: map[server.Id]bool{},
		countryCodes:            map[server.Id]string{},
		healthCounts:            map[server.Id]ProviderEgressHealthCounts{},
		modernEvidence:          map[server.Id]*ProviderModernEvidenceRecord{},
	}
	for clientId, record := range clientIdRecords {
		filter.healthCounts[clientId] = ProviderEgressHealthCounts{
			MeasuredAt:      modernEvidenceTestNow.Add(-time.Minute),
			FirstMeasuredAt: modernEvidenceTestNow.Add(-time.Hour),
			OKCount:         5,
			Total:           5,
		}
		if record != nil {
			filter.modernEvidence[clientId] = record
		}
	}
	return filter
}

// The provider's decision as every pass makes it.
func modernEvidenceTestDecide(filter providerCountFilter, clientId server.Id, settings *EgressIndexSettings) providerEgressDecision {
	countryCode := "us"
	return decideProviderEgress(filter.egressFacts(clientId, &countryCode, nil, nil, settings))
}

// Every outcome from the latest observation: none, each capability missing,
// both missing (the first test), both present, and either way too old.
func TestProviderModernEvidenceOutcomes(t *testing.T) {
	for _, c := range []struct {
		name    string
		record  *ProviderModernEvidenceRecord
		outcome string
	}{
		{name: "no row", record: nil, outcome: ProviderModernOutcomeNoEvidence},
		{name: "both", record: modernEvidenceTestRecord(true, true, time.Hour), outcome: ProviderModernOutcomeModern},
		{name: "windows without post-quantum", record: modernEvidenceTestRecord(false, true, time.Hour), outcome: ProviderModernOutcomeNotPostQuantum},
		{name: "post-quantum without windows", record: modernEvidenceTestRecord(true, false, time.Hour), outcome: ProviderModernOutcomeNoResizableWindows},
		{name: "neither", record: modernEvidenceTestRecord(false, false, time.Hour), outcome: ProviderModernOutcomeNotPostQuantum},
		{name: "both, too old", record: modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge+time.Hour), outcome: ProviderModernOutcomeStaleEvidence},
		{name: "neither, too old", record: modernEvidenceTestRecord(false, false, ProviderModernEvidenceMaxAge+time.Hour), outcome: ProviderModernOutcomeStaleEvidence},
	} {
		if outcome := classifyProviderModernEvidence(c.record, modernEvidenceTestNow); outcome != c.outcome {
			t.Errorf("%s: outcome %s, want %s", c.name, outcome, c.outcome)
		}
	}
	connect.AssertEqual(t, ProviderModernOutcomes, []string{"modern", "not_post_quantum", "no_resizable_windows", "no_evidence", "stale_evidence"})
}

// The post-quantum half of modern, which a post_quantum_encryption request
// reads before the post-quantum marker (readProviderPostQuantumEvidenceClientIds):
// fresh post-quantum evidence with or without resizable windows; no row,
// classical evidence and stale evidence are not, at the same boundary as the
// whole outcome.
func TestProviderModernEvidencePostQuantum(t *testing.T) {
	for _, c := range []struct {
		name        string
		record      *ProviderModernEvidenceRecord
		postQuantum bool
	}{
		{name: "no row", record: nil, postQuantum: false},
		{name: "both", record: modernEvidenceTestRecord(true, true, time.Hour), postQuantum: true},
		{name: "post-quantum without windows", record: modernEvidenceTestRecord(true, false, time.Hour), postQuantum: true},
		{name: "windows without post-quantum", record: modernEvidenceTestRecord(false, true, time.Hour), postQuantum: false},
		{name: "neither", record: modernEvidenceTestRecord(false, false, time.Hour), postQuantum: false},
		{name: "both, too old", record: modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge), postQuantum: false},
		{name: "post-quantum, a microsecond younger than too old", record: modernEvidenceTestRecord(true, false, ProviderModernEvidenceMaxAge-time.Microsecond), postQuantum: true},
	} {
		if postQuantum := providerModernEvidencePostQuantum(c.record, modernEvidenceTestNow); postQuantum != c.postQuantum {
			t.Errorf("%s: post-quantum %t, want %t", c.name, postQuantum, c.postQuantum)
		}
	}
}

// Evidence exactly ProviderModernEvidenceMaxAge old is stale, as a URL
// outcome exactly eight hours old is; a microsecond younger, the smallest
// step the column stores, it still decides.
func TestProviderModernEvidenceStalenessBoundary(t *testing.T) {
	connect.AssertEqual(t, ProviderModernEvidenceMaxAge, 7*24*time.Hour)
	connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge), modernEvidenceTestNow), ProviderModernOutcomeStaleEvidence)
	connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge-time.Microsecond), modernEvidenceTestNow), ProviderModernOutcomeModern)
	connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRecord(false, true, ProviderModernEvidenceMaxAge-time.Microsecond), modernEvidenceTestNow), ProviderModernOutcomeNotPostQuantum)
	// evidence measured just ahead of the evaluating clock is current
	connect.AssertEqual(t, classifyProviderModernEvidence(modernEvidenceTestRecord(true, true, -time.Second), modernEvidenceTestNow), ProviderModernOutcomeModern)
}

// Every provider keeps exactly the buckets the other rules give it, whatever
// its evidence says: Quality, Speed and Online for a passing ratio, Speed and
// Online for an ARIN non-quality one. The decision records whether it is
// modern, which a lookup reads. A provider.yml that still carries the keys of
// the removed modern provider gate gives the settings it gives without them.
func TestModernEvidenceLeavesTheBucketsUnchanged(t *testing.T) {
	settings := func() *EgressIndexSettings {
		pop := server.Config.PushSimpleResource(providerConfigResourceName, []byte("quality_speed_requires_modern_provider: true\nquality_speed_modern_provider_start: 2001-01-01T00:00:00Z\n"))
		defer pop()
		return egressIndexSettings()
	}()
	connect.AssertEqual(t, settings, DefaultEgressIndexSettings())
	records := map[string]*ProviderModernEvidenceRecord{
		ProviderModernOutcomeModern:             modernEvidenceTestRecord(true, true, time.Hour),
		ProviderModernOutcomeNotPostQuantum:     modernEvidenceTestRecord(false, true, time.Hour),
		ProviderModernOutcomeNoResizableWindows: modernEvidenceTestRecord(true, false, time.Hour),
		ProviderModernOutcomeNoEvidence:         nil,
		ProviderModernOutcomeStaleEvidence:      modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge),
	}
	for outcome, record := range records {
		for _, arinNonQuality := range []bool{false, true} {
			clientId := server.NewId()
			filter := modernEvidenceTestFilter(map[server.Id]*ProviderModernEvidenceRecord{clientId: record})
			filter.arinNonQuality[clientId] = arinNonQuality
			decision := modernEvidenceTestDecide(filter, clientId, settings)
			wantReason := ""
			if arinNonQuality {
				wantReason = ProviderExcludedArinNonQuality
			}
			if decision.reason != wantReason || decision.quality == arinNonQuality || !decision.speed || !decision.online || !decision.counted || decision.hardExcluded {
				t.Errorf("%s, arin non-quality %t: decision %+v, want the other rules' buckets", outcome, arinNonQuality, decision)
			}
			if decision.modern != (outcome == ProviderModernOutcomeModern) {
				t.Errorf("%s, arin non-quality %t: decided modern %t", outcome, arinNonQuality, decision.modern)
			}
			score := onlineSuccessTestRankedScore(filter, clientId, decision, settings)
			if score.PassesMinimums[RankModeQuality] == arinNonQuality || !score.PassesMinimums[RankModeSpeed] || !score.Online {
				t.Errorf("%s, arin non-quality %t: published native %v online %t", outcome, arinNonQuality, score.PassesMinimums, score.Online)
			}
		}
	}
}

// The members of each bucket under the outcome their evidence gives: every
// outcome, a provider in every bucket it belongs to and in no other, and a
// provider no rule admits nowhere.
func TestCountProviderModernCountsTheMembersOfEachBucket(t *testing.T) {
	modern, notPostQuantum, noWindows, noEvidence, stale := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
	modernNonQuality, notModernNonQuality, unprobed, unreliable := server.NewId(), server.NewId(), server.NewId(), server.NewId()
	filter := modernEvidenceTestFilter(map[server.Id]*ProviderModernEvidenceRecord{
		modern:              modernEvidenceTestRecord(true, true, time.Hour),
		notPostQuantum:      modernEvidenceTestRecord(false, false, time.Hour),
		noWindows:           modernEvidenceTestRecord(true, false, time.Hour),
		noEvidence:          nil,
		stale:               modernEvidenceTestRecord(true, true, ProviderModernEvidenceMaxAge+time.Minute),
		modernNonQuality:    modernEvidenceTestRecord(true, true, time.Hour),
		notModernNonQuality: modernEvidenceTestRecord(false, true, time.Hour),
		unreliable:          modernEvidenceTestRecord(true, true, time.Hour),
	})
	filter.arinNonQuality[modernNonQuality] = true
	filter.arinNonQuality[notModernNonQuality] = true
	filter.reliabilityFailed[unreliable] = true

	settings := DefaultEgressIndexSettings()
	countryCode := "us"
	counts := newProviderModernCounts()
	for _, clientId := range []server.Id{modern, notPostQuantum, noWindows, noEvidence, stale, modernNonQuality, notModernNonQuality, unprobed, unreliable} {
		facts := filter.egressFacts(clientId, &countryCode, nil, nil, settings)
		countProviderModern(counts, facts, decideProviderEgress(facts))
	}
	connect.AssertEqual(t, counts, map[string]map[string]int64{
		RankModeQuality: {
			ProviderModernOutcomeModern:             1,
			ProviderModernOutcomeNotPostQuantum:     1,
			ProviderModernOutcomeNoResizableWindows: 1,
			ProviderModernOutcomeNoEvidence:         1,
			ProviderModernOutcomeStaleEvidence:      1,
		},
		RankModeSpeed: {
			ProviderModernOutcomeModern:             2,
			ProviderModernOutcomeNotPostQuantum:     2,
			ProviderModernOutcomeNoResizableWindows: 1,
			ProviderModernOutcomeNoEvidence:         1,
			ProviderModernOutcomeStaleEvidence:      1,
		},
		// the unprobed provider is online without evidence
		ProviderEgressBucketOnline: {
			ProviderModernOutcomeModern:             2,
			ProviderModernOutcomeNotPostQuantum:     2,
			ProviderModernOutcomeNoResizableWindows: 1,
			ProviderModernOutcomeNoEvidence:         2,
			ProviderModernOutcomeStaleEvidence:      1,
		},
	})

	// facts gathered without the evidence know no evidence
	counts = newProviderModernCounts()
	countProviderModern(counts, &providerEgressFacts{}, providerEgressDecision{online: true})
	connect.AssertEqual(t, counts[ProviderEgressBucketOnline][ProviderModernOutcomeNoEvidence], int64(1))
}

// One log line per export: per bucket its members, the modern ones and every
// outcome that is not.
func TestProviderModernSummary(t *testing.T) {
	counts := newProviderModernCounts()
	counts[RankModeQuality][ProviderModernOutcomeModern] = 6
	counts[RankModeQuality][ProviderModernOutcomeNoEvidence] = 3
	counts[RankModeQuality][ProviderModernOutcomeNotPostQuantum] = 1
	counts[RankModeSpeed][ProviderModernOutcomeModern] = 7
	counts[RankModeSpeed][ProviderModernOutcomeStaleEvidence] = 2
	connect.AssertEqual(
		t,
		providerModernSummary(counts),
		"quality 10 members, 6 modern, 4 not (not_post_quantum 1, no_resizable_windows 0, no_evidence 3, stale_evidence 0); speed 9 members, 7 modern, 2 not (not_post_quantum 0, no_resizable_windows 0, no_evidence 0, stale_evidence 2); online 0 members, 0 modern, 0 not (not_post_quantum 0, no_resizable_windows 0, no_evidence 0, stale_evidence 0)",
	)
}

// The ingest records nothing for evidence that observed nothing, and refuses
// evidence the table must not hold before any database work: a provider
// without an id, an observation from the future past the clock skew, a
// negative window, or a key exchange name the column cannot store.
func TestRecordProviderModernEvidenceRefusesBeforeTheDatabase(t *testing.T) {
	ctx := context.Background()
	clientId := server.NewId()
	if err := RecordProviderModernEvidence(ctx, clientId, ProviderModernEvidence{E2eNegotiated: true, PostQuantum: true, WindowAdvertised: true}); err != nil {
		t.Fatalf("evidence that observed nothing: %v", err)
	}
	observed := ProviderModernEvidence{
		E2eNegotiated:             true,
		KeyExchange:               "X25519MLKEM768",
		PostQuantum:               true,
		WindowAdvertised:          true,
		MaxReceiveWindowByteCount: 4 * 1024 * 1024,
		ObservedAt:                server.NowUtc().Add(time.Hour),
	}
	if RecordProviderModernEvidence(ctx, server.Id{}, observed) == nil {
		t.Error("evidence without a client id was accepted")
	}
	if RecordProviderModernEvidence(ctx, clientId, observed) == nil {
		t.Error("evidence observed an hour ahead was accepted")
	}

	now := modernEvidenceTestNow
	valid := observed
	valid.ObservedAt = now
	for _, c := range []struct {
		name   string
		change func(*ProviderModernEvidence)
		valid  bool
	}{
		{name: "now", change: func(*ProviderModernEvidence) {}, valid: true},
		{name: "at the skew", change: func(e *ProviderModernEvidence) { e.ObservedAt = now.Add(time.Minute) }, valid: true},
		{name: "past the skew", change: func(e *ProviderModernEvidence) { e.ObservedAt = now.Add(time.Minute + time.Microsecond) }, valid: false},
		{name: "negative window", change: func(e *ProviderModernEvidence) { e.MaxReceiveWindowByteCount = -1 }, valid: false},
		{name: "longest key exchange", change: func(e *ProviderModernEvidence) { e.KeyExchange = strings.Repeat("k", 64) }, valid: true},
		{name: "key exchange too long", change: func(e *ProviderModernEvidence) { e.KeyExchange = strings.Repeat("k", 65) }, valid: false},
		{name: "key exchange not utf-8", change: func(e *ProviderModernEvidence) { e.KeyExchange = "X25519\xff" }, valid: false},
	} {
		evidence := valid
		c.change(&evidence)
		if err := evidence.validate(now); (err == nil) != c.valid {
			t.Errorf("%s: validate = %v, want valid %t", c.name, err, c.valid)
		}
	}
}

// A provider no lookup answers for want of modern evidence is told why and
// what to do and keeps its place in its buckets, and one with modern evidence
// is told nothing of it.
func TestProviderStatusExplainsNotModern(t *testing.T) {
	facts := testingProviderStatusFacts()
	filter := testingProviderStatusFilter(facts)
	settings := DefaultEgressIndexSettings()
	statusOf := func(filter providerCountFilter) *ProviderStatus {
		evaluation := evaluateProviderStatus(facts, filter, settings, testingProviderStatusMinimums)
		return newProviderStatus(facts, evaluation, filter, settings, testingProviderStatusMinimums, testingProviderStatusNow)
	}

	filter.modernEvidence = map[server.Id]*ProviderModernEvidenceRecord{}
	status := statusOf(filter)
	connect.AssertEqual(t, status.Reason, ProviderStatusReasonNotModern)
	for _, part := range []string{"post-quantum", "resizable transfer windows", "update the app"} {
		if !strings.Contains(status.ReasonText, part) {
			t.Errorf("reason text %q does not say %q", status.ReasonText, part)
		}
	}
	connect.AssertEqual(t, status.Admission.Egress, ProviderEgressPass)
	weight := testingProviderStatusNumber(status, ProviderStatusNumberWeightQuality)
	if weight == nil || !weight.Passes {
		t.Errorf("quality weight %+v, want the provider's own place in the quality pool", weight)
	}

	filter.modernEvidence = map[server.Id]*ProviderModernEvidenceRecord{facts.clientId: {
		PostQuantum:     true,
		KeyExchange:     "X25519MLKEM768",
		WindowResizable: true,
		MeasuredAt:      testingProviderStatusNow.Add(-time.Hour),
		FirstMeasuredAt: testingProviderStatusNow.Add(-time.Hour),
		RunCount:        1,
	}}
	connect.AssertEqual(t, statusOf(filter).Reason, ProviderStatusReasonNone)
}
