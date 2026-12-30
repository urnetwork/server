package model

import (
	"testing"
	"time"
)

// Every field of the policy changes the key: each count rule below, the
// probe policy, the reliability minimums, the Online URL ratio and its country
// exemption (schema 4), and the published ARIN serving epoch (schema 5).
func TestProviderEgressCountsPolicyKeySeparatesCountRules(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	minimums := map[int]float64{1: .95, 2: .7, 3: .6}
	base := providerEgressCountsPolicyKey(settings, minimums, 2, 0)
	for name, change := range map[string]func(*EgressIndexSettings){
		"index":       func(s *EgressIndexSettings) { s.MaxFailureIndex++ },
		"evidence":    func(s *EgressIndexSettings) { s.EvidenceMaxAge -= time.Minute },
		"numerator":   func(s *EgressIndexSettings) { s.QualityOkNumerator-- },
		"denominator": func(s *EgressIndexSettings) { s.QualityOkDenominator++ },
		"country":     func(s *EgressIndexSettings) { s.CountryGate = !s.CountryGate },
		"url success": func(s *EgressIndexSettings) { s.OnlineRequiresUrlSuccess = !s.OnlineRequiresUrlSuccess },
		"floor":       func(s *EgressIndexSettings) { s.OnlineSuccessCountryFloor += 0.01 },
		"margin":      func(s *EgressIndexSettings) { s.OnlineSuccessCountryFloorMargin += 0.01 },
		"url ratio":   func(s *EgressIndexSettings) { s.OnlineUrlSuccessRatio += 0.1 },
		"url ratio exemption": func(s *EgressIndexSettings) {
			s.OnlineUrlRatioCountryExemption = !s.OnlineUrlRatioCountryExemption
		},
		"failed in a row": func(s *EgressIndexSettings) { s.OnlineMaxFailedInARow = ProviderOnlineMaxFailedInARow },
	} {
		t.Run(name, func(t *testing.T) {
			changed := *settings
			change(&changed)
			if providerEgressCountsPolicyKey(&changed, minimums, 2, 0) == base {
				t.Fatal("different count policy reused the snapshot key")
			}
		})
	}
	if providerEgressCountsPolicyKey(settings, minimums, -1, 0) == base ||
		providerEgressCountsPolicyKey(settings, map[int]float64{1: .8, 2: .7, 3: .6}, 2, 0) == base {
		t.Fatal("probe-policy error, or reliability change reused the snapshot key")
	}
	// Quality counts follow the published ARIN serving epoch
	if providerEgressCountsPolicyKey(settings, minimums, 2, 1700000000) == base ||
		providerEgressCountsPolicyKey(settings, minimums, 2, 1700000000) == providerEgressCountsPolicyKey(settings, minimums, 2, 1700086400) {
		t.Fatal("a different ARIN serving epoch reused the snapshot key")
	}
}

func TestProviderEgressCountsPolicyKeyIgnoresUnrelatedRequestSettings(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	minimums := map[int]float64{1: .95, 2: .7, 3: .6}
	base := providerEgressCountsPolicyKey(settings, minimums, 2, 0)
	settings.NativeReaderEnabled = !settings.NativeReaderEnabled
	settings.RequestSettingsMaxAge += time.Minute
	settings.BackfillTierOffset++
	settings.MinScoredLoads++
	settings.ClassWeights = map[string]int{"synthetic": 100}
	settings.DefaultClassWeight++
	settings.EvidenceMaxAge += time.Hour // Already capped by the accepted-health maximum.
	if providerEgressCountsPolicyKey(settings, minimums, 2, 0) != base {
		t.Fatal("request-only settings or ineffective evidence age split the aggregate cache")
	}
}

// The native URL-run minimums are code, not settings, held in a var
// (providerNativeMinRuns) beside the policy: a worker built with other
// minimums, or none, counts the buckets differently, so each minimum, and
// their absence, changes the key, and the same minimums give the same key.
func TestProviderEgressCountsPolicyKeySeparatesNativeMinRuns(t *testing.T) {
	settings := DefaultEgressIndexSettings()
	minimums := map[int]float64{1: .95, 2: .7, 3: .6}
	key := func() string {
		return providerEgressCountsPolicyKey(settings, minimums, 2, 0)
	}
	original := providerNativeMinRuns
	t.Cleanup(func() { providerNativeMinRuns = original })
	base := key()
	for _, c := range []struct {
		name   string
		change func(*providerNativeMinRunsPolicy)
	}{
		{name: "quality runs", change: func(p *providerNativeMinRunsPolicy) { p.QualityMinMeasuredUrlRuns++ }},
		{name: "quality span", change: func(p *providerNativeMinRunsPolicy) { p.QualityMinMeasuredUrlSpan += time.Minute }},
		{name: "speed runs", change: func(p *providerNativeMinRunsPolicy) { p.SpeedMinMeasuredUrlRuns++ }},
		{name: "no minimums", change: func(p *providerNativeMinRunsPolicy) { *p = providerNativeMinRunsPolicy{} }},
	} {
		providerNativeMinRuns = original
		c.change(&providerNativeMinRuns)
		if key() == base {
			t.Errorf("%s: other native URL-run minimums reused the snapshot key", c.name)
		}
	}
	providerNativeMinRuns = original
	if key() != base {
		t.Fatal("the same native URL-run minimums changed the snapshot key")
	}
}
