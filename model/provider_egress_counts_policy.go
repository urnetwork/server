package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/urnetwork/server"
)

// ProviderEgressCountsPolicyKey separates shared dashboard snapshots when
// workers resolve different count rules. This is not a data-generation key:
// observed providers and accepted health results retain the snapshot's age.
// It resolves the rules at the moment of the call; the dashboard cache checks
// it before and after each fill, so a fill that spans a change of the rules
// is never published. The ARIN
// serving epoch the counts follow (ArindbServingEpoch) is part of the rules,
// so a canary switch starts a fresh snapshot instead of serving the previous
// choice's. The caller reads it; the key itself does no I/O.
func ProviderEgressCountsPolicyKey(arinServingEpoch int64) string {
	return providerEgressCountsPolicyKey(
		egressIndexSettings(), providerEgressTestEnabled(),
		providerReliabilityMinimums(), SelectedProviderUrlProbePolicyVersion(),
		server.NowUtc(), arinServingEpoch,
	)
}

func providerEgressCountsPolicyKey(
	settings *EgressIndexSettings,
	enabled bool,
	minimums map[int]float64,
	probePolicyVersion int,
	now time.Time,
	arinServingEpoch int64,
) string {
	// Increment the schema when count semantics change. Request-only cache and
	// routing settings do not change this aggregate and are intentionally absent.
	// Schema 2 adds the URL-success rule and its no_success reason, which a
	// schema 1 snapshot neither applies nor carries. The floor's margin
	// changes which countries the dashboard counts exempt, so it is part of
	// the policy too. Schema 3 adds the modern provider gate, its not_modern
	// reason and its shadow counts; whether the gate is on at now moves
	// providers between the buckets and that reason, and its evidence window
	// is code. The gate is keyed by that decision, not by its switch, so
	// workers that decide alike share a snapshot: an absent switch and false
	// both decide off (FP2-MODERN.md). 4 = the URL ratio, 5 = the ARIN
	// serving epoch.
	policy := struct {
		Schema                             int
		MaxIndex                           int
		EvidenceMaxAge                     time.Duration
		QualityNumerator                   int
		QualityDenominator                 int
		CountryGate                        bool
		EgressEnabled                      bool
		ReliabilityMinimum                 [3]float64
		ProbePolicyVersion                 int
		OnlineRequiresUrlSuccess           bool
		OnlineSuccessCountryFloor          float64
		OnlineSuccessCountryFloorMargin    float64
		QualitySpeedRequiresModernProvider bool
		// Schema 4 adds the Online URL ratio and its low_success reason: the
		// ratio and its country exemption move providers out of Online and
		// the counts, and a schema 3 snapshot carries no such reason.
		OnlineUrlSuccessRatio          float64
		OnlineUrlRatioCountryExemption bool
		// Schema 5 selects Quality by the published ARIN serving epoch, which
		// a schema 4 snapshot did not.
		ArinServingEpoch int64
		// Schema 6 carries the Online members' modern outcomes
		// (ProviderEgressCounts.ModernOnlineCounts, FP2-MODERN.md), which a
		// schema 5 snapshot does not, and whose wire field a schema 5 reader
		// refuses.
		// Schema 7 adds the zero-carry verdict (provider_zero_carry.go) and
		// its zero_carry reason, a hard exclusion a schema 6 snapshot neither
		// applies nor carries, and whose reason set a schema 6 reader refuses.
		// Schema 8 carries the classified decision's capability and
		// post-quantum counts (ProviderEgressCounts.CapabilityCounts and
		// PostQuantumCounts, FP2-PROTOCOL.md §8.1), which a schema 7 snapshot
		// does not, and whose wire fields a schema 7 reader refuses.
	}{
		Schema: 8, MaxIndex: settings.MaxIndex(),
		EvidenceMaxAge:   min(settings.EvidenceMaxAge, ProviderEgressHealthMaxAge),
		QualityNumerator: settings.QualityOkNumerator, QualityDenominator: settings.QualityOkDenominator,
		CountryGate: settings.CountryGate, EgressEnabled: enabled,
		ReliabilityMinimum:                 [3]float64{minimums[1], minimums[2], minimums[3]},
		ProbePolicyVersion:                 probePolicyVersion,
		OnlineUrlSuccessRatio:              settings.OnlineUrlSuccessRatio,
		OnlineUrlRatioCountryExemption:     settings.OnlineUrlRatioCountryExemption,
		OnlineRequiresUrlSuccess:           settings.OnlineRequiresUrlSuccess,
		OnlineSuccessCountryFloor:          settings.OnlineSuccessCountryFloor,
		OnlineSuccessCountryFloorMargin:    settings.OnlineSuccessCountryFloorMargin,
		QualitySpeedRequiresModernProvider: settings.RequiresModernProvider(now),
		ArinServingEpoch:                   arinServingEpoch,
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		panic(err)
	}
	// The native URL-run minimums (egress_native_min_runs.go) move a provider
	// whose passing ratio rests on too few runs out of Quality and Speed to
	// unprobed, which a snapshot of any schema above counted in both. The key
	// covers them beside the policy rather than in a new schema, so the change
	// applies alike to every line of workers that carries one schema.
	nativeMinRuns, err := json.Marshal(providerNativeMinRuns)
	if err != nil {
		panic(err)
	}
	encoded = append(encoded, nativeMinRuns...)
	// Beside the policy for the same reason: the number of runs in a row that
	// takes a provider out of Online (egress_index.go, OnlineMaxFailedInARow).
	// Off, it leaves the key as it is without the rule, so workers that do not
	// have the rule yet share their snapshot with those that do.
	if 0 < settings.OnlineMaxFailedInARow {
		inARow, err := json.Marshal(settings.OnlineMaxFailedInARow)
		if err != nil {
			panic(err)
		}
		encoded = append(encoded, inARow...)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
