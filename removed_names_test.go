package server

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A setting, switch or function that was removed, and why it may not return
// under the same name: a deployment, a stored row or an older release can
// still carry the name with its old meaning.
type removedName struct {
	name string
	// every directory but these, slash separated from the repository root, is
	// checked: a migration's text and a retired task's name stay as they were
	allowedPaths []string
}

// Add a name here in the change that removes it.
var removedNames = []removedName{
	// an exchange setting nothing had read since packet allowance became
	// Redis-only
	{name: "ContractHoleCompatibilityFallback"},
	// a constant false that kept a branch for a stopped stats export
	{name: "exportStatsDisabled"},
	// two fields of a location search that never changed its answer; clients
	// still send them and the search ignores them
	{name: "max_distance_fraction"},
	{name: "enable_max_distance_fraction"},
	// provider.yml's old rollout switch of the provider tests, which no
	// decision read any more; its false read as if the tests were off
	{name: "enable_egress_test"},
	// connect's larger HTTP/3 receive windows and the bound on their sum,
	// which only tests ever set
	{name: "H3MaxStreamReceiveWindow"},
	{name: "H3MaxTotalConnectionReceiveWindow"},
	// the comparison of the latency split with the even split of a shared
	// subnet's reliability, and the test on half the subnets, over since
	// every subnet follows the latency split
	{name: "runSubnetLatencyShadow"},
	{name: "subnetLatencySplitEverySubnetFrom"},
	// what was left of the capability probe after its task was retired: the
	// monitor's signal, its page query and the settings nothing reads
	{name: "NewCapabilityProbeSignal"},
	{name: "GetProviderCapabilityProbePage"},
	{name: "capability_probe.yml"},
	// the switch that kept providers without modern evidence out of Quality
	// and Speed, its start date, its counts and the monitor's signal: every
	// lookup answers only modern providers instead
	{name: "RequiresModernProvider"},
	{name: "quality_speed_requires_modern_provider"},
	{name: "quality_speed_modern_provider_start"},
	{name: "provider_modern_gate_shadow"},
	{name: "NewModernGateReadinessSignal"},
	// a validator that asked often got false data past the soft limits, and a
	// provider could be measured only so often per interval; both were always
	// off, and a request over the hard limits is refused
	{name: "SoftLimitsEnabled"},
	{name: "SeedRateSoftLimit"},
	{name: "ActiveTrailsSoftLimit"},
	{name: "EligibilityInterval"},
	{name: "EligibilityBurst"},
	// three ways to hand out the welcome offer that were never set up: a named
	// Play promotion code, a list of App Store codes shipped as a file, and one
	// App Store code for everybody
	{name: "play_promotion_code"},
	{name: "apple_offer_codes_path"},
	{name: "apple_offer_code_batch_prefix"},
	{name: "apple_custom_offer_code"},
	{name: "ParseAppleOfferCodeCsv"},
	// two places for an experiment that no code asks for a variant: one set up
	// there would assign networks and show them nothing
	{name: "ExperimentSurfaceOfferAccount"},
	{name: "ExperimentSurfaceCadence"},
	// two sources of search numbers, one without an account and one that
	// waited for files uploaded by hand
	{name: "yandex_webmaster"},
	{name: "baidu_search_resource_platform"},
	// the pages of the nightly results behind a token of their own, which no
	// deployment had set up: the results are read from their tables
	{name: "admin/onboarding/results"},
	{name: "admin/onboarding/email-tracker"},
	{name: "admin/onboarding/experiments"},
	{name: "admin/reengagement/results"},
	{name: "admin_bearers"},
	{name: "EffectiveMinExposures"},
	// a tool that recorded the actual fee of an operator transaction by hand,
	// from a signed conversion policy that was never set up
	{name: "SettleStTransactionNativeFee"},
	{name: "SettleNativeTransactionFee"},
	{name: "native-fee-denomination-policy.yml"},
	{name: "native-fee-denomination-authority.yml"},
	// the readers of the provider totals rows that settlement queued before
	// 2026-11-11
	{name: "ApplyLegacyProviderTotals"},
	{name: "DrainLegacyProviderTotals", allowedPaths: []string{"taskworker/taskworker.go"}},
	{name: "legacy_provider_totals_drain"},
	{name: "provider_totals.yml"},
}

// No Go source outside tests holds a removed name as a word of its own, in
// code, in a string or in a comment.
func TestRemovedNamesStayRemoved(t *testing.T) {
	if len(removedNames) == 0 {
		t.Fatal("no removed name is listed")
	}
	quotedNames := []string{}
	for _, removed := range removedNames {
		quotedNames = append(quotedNames, regexp.QuoteMeta(removed.name))
	}
	word := regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(` + strings.Join(quotedNames, "|") + `)(?:[^A-Za-z0-9_]|$)`)
	sourceCount := 0
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "third_party", "node_modules", "sim-latency":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sourceCount += 1
		slashPath := filepath.ToSlash(path)
		for i, line := range strings.Split(string(source), "\n") {
			for _, match := range word.FindAllStringSubmatch(line, -1) {
				removedIndex := slices.IndexFunc(removedNames, func(removed removedName) bool {
					return removed.name == match[1]
				})
				if slices.Contains(removedNames[removedIndex].allowedPaths, slashPath) {
					continue
				}
				t.Errorf("%s:%d names %s, which was removed", slashPath, i+1, match[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// the walk read this repository, not an empty directory
	if sourceCount < 1000 {
		t.Fatalf("only %d Go sources were read", sourceCount)
	}
}
