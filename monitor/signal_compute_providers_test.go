package monitor

// SIGNALS.md §33.2 (CSRV-M12-06): each provider page at its line and not below it, each provider its own target.

import (
	"strings"
	"testing"
)

// A canary gap of 2.1% pages its provider, and 1.9% does not page the other.
func TestComputeCanaryGapPagesPastTwoPercent(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-canary-gap", "value", 0.021, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-canary-gap", "value", 0.019, map[string]string{"provider": "provider-b"}),
	})
	gaps := computeTestFindings(findings, "compute-canary-gap")
	if gaps["provider-a"].healthy || !gaps["provider-b"].healthy {
		t.Errorf("gaps: %+v", gaps)
	}
}

// A provider failing every call for the window pages, and one with a call answered does not; one with no call is not
// judged failing.
func TestComputeProviderFailingEveryCallPages(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-provider-failing", "calls", 40, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-provider-failing", "ok", 0, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-provider-failing", "calls", 40, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-provider-failing", "ok", 1, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-provider-failing", "calls", 0, map[string]string{"provider": "provider-c"}),
	})
	failing := computeTestFindings(findings, "compute-provider-failing")
	if failing["provider-a"].healthy || !failing["provider-b"].healthy || !failing["provider-c"].healthy {
		t.Errorf("failing: %+v", failing)
	}
}

// Attestation failures page past 5%; disputes page past 0.5% only from 3 networks; a balance under a day pages.
func TestComputeProviderSharesPageAtTheirLines(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-attestation-failures", "all", 100, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-attestation-failures", "failed", 6, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-attestation-failures", "all", 100, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-attestation-failures", "failed", 4, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-dispute-rate", "calls", 1000, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-dispute-rate", "disputes", 6, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-dispute-rate", "networks", 3, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-dispute-rate", "calls", 1000, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-dispute-rate", "disputes", 6, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-dispute-rate", "networks", 2, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-provider-balance-low", "page", 1, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-provider-balance-low", "days", 4.5, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-provider-balance-low", "page", 0, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-provider-balance-low", "days", 6, map[string]string{"provider": "provider-b"}),
		computeTestSample("compute-provider-balance-low", "page", 1, map[string]string{"provider": "provider-c"}),
	})
	attestation := computeTestFindings(findings, "compute-attestation-failures")
	disputes := computeTestFindings(findings, "compute-dispute-rate")
	balance := computeTestFindings(findings, "compute-provider-balance-low")
	if attestation["provider-a"].healthy || !attestation["provider-b"].healthy {
		t.Errorf("attestation: %+v", attestation)
	}
	if disputes["provider-a"].healthy || !disputes["provider-b"].healthy {
		t.Errorf("disputes: %+v", disputes)
	}
	// the check's decision pages: provider-a at 4.5 days, under a prepaid account's 5, and provider-c, which could not
	// be read and so has no days; provider-b at 6 days does not
	if balance["provider-a"].healthy || !balance["provider-b"].healthy || balance["provider-c"].healthy {
		t.Errorf("balance: %+v", balance)
	}
}

// A provider with a listed model short of instances pages while there is one, and one with none does not (§4.3's E7).
func TestComputeModelInstancesPage(t *testing.T) {
	findings := computeTestFindings(computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-model-instances-low", "value", 1, map[string]string{"provider": "provider-a"}),
		computeTestSample("compute-model-instances-low", "value", 0, map[string]string{"provider": "provider-b"}),
	}), "compute-model-instances-low")
	if short, ok := findings["provider-a"]; !ok || short.healthy || short.unobservable || !strings.Contains(short.action, "names the model") {
		t.Fatalf("a model short of instances: %+v", short)
	}
	if whole, ok := findings["provider-b"]; !ok || !whole.healthy {
		t.Fatalf("a provider with every model served: %+v", whole)
	}
}

// An operator alarm or an unreadable wallet check must page the compute rota.
func TestComputeChainStopPages(t *testing.T) {
	settings := computeTestSettings("providers")
	findings := computeFamilyJudge(computeProvidersFamily(), settings, []*sidecarStorageSample{
		computeTestLive(),
		computeTestSample("compute-chain-stopped", "alarms", 1, nil),
	})
	result, ok := computeTestFindings(findings, "compute-chain-stopped")["compute"]
	if !ok || result.healthy || result.unobservable {
		t.Fatalf("chain stop page %+v", result)
	}
}

// A historical alarm still pages the rota, without assuming an automatic cap change took place.
func TestComputeGammaUnknownSpendPage(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(), computeTestSample("compute-gamma-unknown-spend", "alarms", 1, nil),
	})
	legacy, ok := computeTestFindings(findings, "compute-gamma-unknown-spend")["compute"]
	row, listed := pageClassOf("compute-gamma-unknown-spend")
	if !ok || legacy.healthy || legacy.unobservable || !listed || row.action != legacy.action ||
		!strings.Contains(row.action, "two-operator") || strings.Contains(row.action, "cap is 0") {
		t.Fatalf("gamma action %+v, page %+v", legacy, row)
	}
	balance, ok := pageClassOf("compute-provider-balance-low")
	if !ok || !strings.Contains(balance.row, "Chutes") || !strings.Contains(balance.action, "7 days") || !strings.Contains(balance.action, "14 days") {
		t.Fatalf("provider balance procedure %+v", balance)
	}
}

// A direct provider the settlement job cannot ask pages, and the page says what may be missing.
func TestComputeDirectSettleUnreadPage(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(), computeTestSample("compute-direct-settle-unread", "alarms", 1, nil),
	})
	result, ok := computeTestFindings(findings, "compute-direct-settle-unread")["compute"]
	row, listed := pageClassOf("compute-direct-settle-unread")
	if !ok || result.healthy || result.unobservable || !listed || row.action != result.action || !strings.Contains(row.action, "compute_gamma.yml") {
		t.Fatalf("unread direct provider page %+v, class %+v", result, row)
	}
}

// Each other direct alarm kind reaches its own rule: a privacy fault, a provider out of the catalog or that should be,
// and a mismatch nobody kept page. One mismatch or substitution warns, since a modified client can make one.
func TestComputeDirectAlarmsEachReachTheirRule(t *testing.T) {
	settings := computeTestSettings("providers")
	rules := map[string]*computeRule{}
	for _, rule := range computeProvidersFamily().rules {
		rules[rule.class] = rule
	}
	for _, alarm := range []struct {
		kind  string
		class string
		says  string
	}{
		{kind: "direct_zero_retention", class: "compute-direct-zero-retention", says: "compute provider suspend"},
		{kind: "direct_receipts", class: "compute-direct-receipts", says: "compute provider resume"},
		{kind: "direct_receipts_suspend", class: "compute-direct-receipts-suspend", says: "compute provider suspend"},
		{kind: "direct_mismatch_flag", class: "compute-direct-mismatch-flag", says: "compute_direct_mismatch"},
		{kind: "settlement_key", class: "compute-direct-settlement-key", says: "compute-settlement-tag.yml"},
		{kind: "direct_substitution", class: "compute-direct-substitution"},
		{kind: "direct_mismatch", class: "compute-direct-mismatch"},
	} {
		rule := rules[alarm.class]
		if rule == nil || !strings.Contains(rule.expressions("main", settings)["alarms"], `kind=~"`+alarm.kind+`"`) {
			t.Fatalf("no rule of %s reads %s", alarm.class, alarm.kind)
		}
		findings := computeFamilyJudge(computeProvidersFamily(), settings, []*sidecarStorageSample{
			computeTestLive(), computeTestSample(alarm.class, "alarms", 1, nil),
		})
		result, ok := computeTestFindings(findings, alarm.class)["compute"]
		if !ok || result.healthy || result.unobservable || (result.tier == tierPage) != (alarm.says != "") {
			t.Fatalf("one %s found %+v", alarm.kind, result)
		}
		row, pages := pageClassOf(alarm.class)
		if pages != (alarm.says != "") || pages && (row.action != result.action || !strings.Contains(row.action, alarm.says)) {
			t.Fatalf("%s pages %t with %+v", alarm.class, pages, row)
		}
	}
}

// A payment uncredited past its time pages, and the page says how its provider comes back.
func TestComputeProviderUncreditedPage(t *testing.T) {
	findings := computeFamilyJudge(computeProvidersFamily(), computeTestSettings("providers"), []*sidecarStorageSample{
		computeTestLive(), computeTestSample("compute-provider-uncredited", "alarms", 1, nil),
	})
	result, ok := computeTestFindings(findings, "compute-provider-uncredited")["compute"]
	row, listed := pageClassOf("compute-provider-uncredited")
	if !ok || result.healthy || result.unobservable || !listed || row.action != result.action || !strings.Contains(row.action, "compute provider resume") {
		t.Fatalf("uncredited page %+v, class %+v", result, row)
	}
}
