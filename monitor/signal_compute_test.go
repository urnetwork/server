package monitor

// §33's compute families together (CSRV-M12-06; DESIGN-COMPUTE §14.7): off without monitor.yml's compute block or
// with a family it does not enable, blind with a block that does not read or with no current series, every metric a
// family reads documented in SIGNALS.md §33, and no query keeping a label that could name a network. Pure: the query
// is the test's.

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// An alarm's series is born by its first alarm, and a provider's disputes' by its first dispute, so each is counted from
// zero where its series was born inside the window: increase() reads such a series as flat, and the alarm's page would
// never come.
func TestComputeRareCountersCountTheirFirstEvent(t *testing.T) {
	settings := computeTestSettings()
	counted := map[string]int{}
	for _, family := range computeTestFamilies() {
		for _, rule := range family.rules {
			for name, expression := range computeTestExpressions(t, family, rule, settings) {
				for _, metric := range []string{computeMetricAlarms, computeMetricDisputes} {
					if !strings.Contains(expression, metric+"{") {
						continue
					}
					counted[metric] += 1
					if strings.Contains(expression, "increase(") || !strings.Contains(expression, "max_over_time("+metric+"{") || !strings.Contains(expression, "]) * 0") {
						t.Errorf("%s's %s reads %s without its first event: %s", rule.class, name, metric, expression)
					}
				}
			}
		}
	}
	if counted[computeMetricAlarms] < 10 || counted[computeMetricDisputes] != 1 {
		t.Fatalf("the rules read %v", counted)
	}
}

// The page of a provider's disputes is a share of its calls, so both are counted alike: calls whose series were born in
// the window, as a provider's called now and then are, would be left out by increase(), and an honest share page.
func TestComputeDisputeRateCountsItsCallsAsItsDisputes(t *testing.T) {
	settings := computeTestSettings()
	rules := 0
	for _, rule := range computeProvidersFamily().rules {
		if rule.class != "compute-dispute-rate" {
			continue
		}
		rules += 1
		expressions := rule.expressions("synthetic", settings)
		counted := strings.ReplaceAll(expressions["disputes"], computeMetricDisputes+"{", computeMetricProviderCalls+"{")
		if expressions["calls"] != counted {
			t.Errorf("calls are counted as %s, disputes as %s", expressions["calls"], expressions["disputes"])
		}
	}
	if rules != 1 {
		t.Fatalf("%d rules", rules)
	}
}

// A counted series is taken from its last value before the window, looked for over a day: at the window's start alone,
// a pause of the pushes there reads as a series born in the window, and pages again for all it ever counted.
func TestCountedSeriesLookBackPastAPauseOfThePushes(t *testing.T) {
	want := `sum(max_over_time(urnetwork_compute_alarms_total{env="synthetic",kind="a"}[600s]) - ` +
		`(last_over_time(urnetwork_compute_alarms_total{env="synthetic",kind="a"}[86400s] offset 600s) or ` +
		`max_over_time(urnetwork_compute_alarms_total{env="synthetic",kind="a"}[600s]) * 0))`
	settings := computeTestSettings()
	if got := computeCounted("synthetic", settings, computeMetricAlarms, settings.AlarmWindow, "", `kind="a"`); got != want {
		t.Errorf("the alarms are counted by %s", got)
	}
	if storage := DefaultSidecarStorageSettings(); storage.CountedStartLookback < 5*time.Minute || settings.CountedStartLookback < 5*time.Minute {
		t.Errorf("a start within Mimir's own five minutes: %s, %s", storage.CountedStartLookback, settings.CountedStartLookback)
	}
}

// The settings with families enabled. The policy family's source is where devices fetch the policy, not Mimir
// (signal_compute_policy.go), so here it is an address nothing answers at: no test reads the published one.
func computeTestSettings(families ...string) *ComputeMonitorSettings {
	settings := DefaultComputeMonitorSettings()
	settings.Families = families
	settings.PolicyServingUrl = "http://127.0.0.1:0"
	return settings
}

// A probe env over settings.
func computeTestEnv(settings *ComputeMonitorSettings) *probeEnv {
	return &probeEnv{cfg: &monitorConfig{env: "synthetic", compute: settings}, now: func() time.Time {
		return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	}}
}

// The liveness sample every enabled family needs.
func computeTestLive() *sidecarStorageSample {
	return &sidecarStorageSample{check: computeLivenessTag, value: 1}
}

// A rule's sample.
func computeTestSample(class string, tag string, value float64, labels map[string]string) *sidecarStorageSample {
	return &sidecarStorageSample{check: computeRuleTag(class, tag), value: value, labels: labels}
}

// The findings of class, by target.
func computeTestFindings(findings []finding, class string) map[string]finding {
	targetFindings := map[string]finding{}
	for _, f := range findings {
		if f.class == class {
			targetFindings[f.target] = f
		}
	}
	return targetFindings
}

// Every family's.
func computeTestFamilies() []*computeFamily {
	return []*computeFamily{computeLedgerFamily(), computeProvidersFamily(), computePolicyFamily(), computeSearchFamily(), computeEnclavesFamily()}
}

// What rule asks Mimir for. A family that reads another source has no rule that asks, and each rule of the others does.
func computeTestExpressions(t *testing.T, family *computeFamily, rule *computeRule, settings *ComputeMonitorSettings) map[string]string {
	t.Helper()
	if family.read != nil {
		if rule.expressions != nil {
			t.Errorf("%s asks Mimir, which its family %s does not read", rule.class, family.family)
		}
		return nil
	}
	if rule.expressions == nil {
		t.Errorf("%s reads nothing: its family %s reads Mimir", rule.class, family.family)
		return nil
	}
	return rule.expressions("synthetic", settings)
}

// Without the block each family reports itself configured off, and with a block that does not enable it, too; a block
// that does not read is blind; none of these asks Mimir.
func TestComputeSignalsAreOffWithoutTheirBlock(t *testing.T) {
	queried := 0
	query := func(ctx context.Context, env *probeEnv, text string) ([]*sidecarStorageSample, error) {
		queried += 1
		return nil, nil
	}
	broken := DefaultComputeMonitorSettings()
	broken.ConfigError = "compute names \"x\", which is no family of §33"
	for _, family := range computeTestFamilies() {
		for label, settings := range map[string]*ComputeMonitorSettings{
			"no block":              nil,
			"another family alone":  computeTestSettings(slices.DeleteFunc(slices.Clone(computeFamilies), func(other string) bool { return other == family.family })...),
			"a block that is empty": computeTestSettings(),
		} {
			findings := computeFamilyFindings(context.Background(), computeTestEnv(settings), family, settings, query)
			if len(findings) != 1 || !findings[0].configuredOff || findings[0].class != family.unobservableClass {
				t.Errorf("%s with %s: %+v", family.key, label, findings)
			}
		}
		findings := computeFamilyFindings(context.Background(), computeTestEnv(broken), family, broken, query)
		if len(findings) != 1 || !findings[0].unobservable || findings[0].configuredOff {
			t.Errorf("%s with a broken block: %+v", family.key, findings)
		}
	}
	if queried != 0 {
		t.Fatalf("Mimir was asked %d times", queried)
	}
	// monitor.yml's block, as config.go loads it
	if loadComputeMonitorSettings(nil) != nil {
		t.Error("no block loads settings")
	}
	if settings := loadComputeMonitorSettings(&computeMonitorYaml{Families: []string{"ledger", "search"}}); settings.ConfigError != "" || !slices.Equal(settings.Families, []string{"ledger", "search"}) {
		t.Errorf("ledger and search load as %+v", settings)
	}
	for _, families := range [][]string{{"ledger", "ledger"}, {"treasury"}} {
		if settings := loadComputeMonitorSettings(&computeMonitorYaml{Families: families}); settings.ConfigError == "" {
			t.Errorf("%v loads", families)
		}
	}
}

// An enabled family with no current liveness series reads its visibility class, which holds its pages open; one whose
// query fails reads it too, as the policy's does where its source does not answer; and with the liveness current, a rule
// whose own series is absent reads unobservable.
func TestComputeSignalReadsUnobservableWithoutSeries(t *testing.T) {
	for _, family := range computeTestFamilies() {
		settings := computeTestSettings(family.family)
		empty := func(ctx context.Context, env *probeEnv, text string) ([]*sidecarStorageSample, error) {
			return nil, nil
		}
		findings := computeFamilyFindings(context.Background(), computeTestEnv(settings), family, settings, empty)
		if len(findings) != 1 || findings[0].class != family.unobservableClass || !findings[0].isUnobservable() {
			t.Errorf("%s with no series: %+v", family.key, findings)
		}
		failing := func(ctx context.Context, env *probeEnv, text string) ([]*sidecarStorageSample, error) {
			return nil, errors.New("mimir did not answer")
		}
		findings = computeFamilyFindings(context.Background(), computeTestEnv(settings), family, settings, failing)
		if len(findings) != 1 || findings[0].class != family.unobservableClass || !findings[0].isUnobservable() {
			t.Errorf("%s with a failed query: %+v", family.key, findings)
		}
	}
	// the settlement lag's gauge absent while the family is live
	findings := computeFamilyJudge(computeLedgerFamily(), computeTestSettings("ledger"), []*sidecarStorageSample{computeTestLive()})
	if lag := computeTestFindings(findings, "compute-settlement-lag")["compute"]; !lag.unobservable || lag.healthy {
		t.Errorf("an absent lag reads %+v", lag)
	}
	// an alarm counter's absence is no alarm
	if rollup := computeTestFindings(findings, "compute-rollup-mismatch")["compute"]; !rollup.healthy {
		t.Errorf("no alarm series reads %+v", rollup)
	}
}

// Every metric a family's query reads, and every one §33's list holds, is documented in SIGNALS.md §33.
func TestComputeMetricNamesAreDocumented(t *testing.T) {
	catalog, err := os.ReadFile("SIGNALS.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(catalog), "## 33. Compute ")
	if start < 0 {
		t.Fatal("SIGNALS.md has no §33")
	}
	section := string(catalog[start:])
	if next := strings.Index(section[1:], "\n## "); 0 <= next {
		section = section[:next+1]
	}
	metricPattern := regexp.MustCompile(`urnetwork_compute_[a-z_]+`)
	read := map[string]bool{}
	for _, family := range computeTestFamilies() {
		for _, name := range metricPattern.FindAllString(computeFamilyQuery("synthetic", DefaultComputeMonitorSettings(), family), -1) {
			read[name] = true
		}
	}
	if len(read) < 20 {
		t.Fatalf("the families read %d metrics", len(read))
	}
	for name := range read {
		if !slices.Contains(computeMetricNames, name) {
			t.Errorf("%s is read and not in computeMetricNames", name)
		}
	}
	for _, name := range computeMetricNames {
		if !strings.Contains(section, "`"+name) {
			t.Errorf("%s is not documented in SIGNALS.md §33", name)
		}
	}
}

// No family's query keeps a label but a catalog provider, a search engine or cache alert model, or matches on one that could name a network, member,
// sidecar or request: its matchers are the environment and closed sets (I-13).
func TestComputeQueriesHoldNoNetworkLabel(t *testing.T) {
	for _, family := range computeTestFamilies() {
		query := computeFamilyQuery("synthetic", DefaultComputeMonitorSettings(), family)
		for _, group := range regexp.MustCompile(`by \(([^)]*)\)`).FindAllStringSubmatch(query, -1) {
			if group[1] == "model" && family.family == computeFamilyLedger && strings.Count(query, "by (model)") == 1 && strings.Contains(query, "max by (model) (("+computeMetricCacheDay) {
				continue
			}
			// web search's engines are the build's own two names
			if group[1] != "provider" && !(group[1] == "engine" && family.family == computeFamilySearch) {
				t.Errorf("%s keeps %q", family.key, group[1])
			}
		}
		for _, matcher := range regexp.MustCompile(`([a-z_]+)(=~|=)"`).FindAllStringSubmatch(query, -1) {
			if !slices.Contains([]string{"env", "state", "outcome", "result", "class", "kind", "monitor_check"}, matcher[1]) {
				t.Errorf("%s matches on %s", family.key, matcher[1])
			}
		}
	}
}

// Every page class a family reports has its row and is a page class, and every compute row a family's rule. A rule that
// only warns has neither.
func TestComputePageClassesHaveTheirRules(t *testing.T) {
	ruleClasses, warnClasses := map[string]bool{}, []string{}
	for _, family := range computeTestFamilies() {
		if alertClassKinds[family.unobservableClass] != visibilityAlertClass {
			t.Errorf("%s is not a visibility class", family.unobservableClass)
		}
		for _, rule := range family.rules {
			ruleClasses[rule.class] = true
			if rule.findingTier() != tierPage {
				warnClasses = append(warnClasses, rule.class)
				if _, ok := pageClassOf(rule.class); ok || alertClassKinds[rule.class] != incidentAlertClass {
					t.Errorf("%s warns and is classed as a page", rule.class)
				}
				continue
			}
			if _, ok := pageClassOf(rule.class); !ok || alertClassKinds[rule.class] != pageAlertClass {
				t.Errorf("%s has no page row", rule.class)
			}
		}
	}
	if len(ruleClasses) != 63 {
		t.Errorf("the families report %d classes, want 63: a new rule needs its row here, in SIGNALS.md §33 and in alert_classes.go", len(ruleClasses))
	}
	slices.Sort(warnClasses)
	if want := []string{
		"compute-abuse-hold-enclaves",
		"compute-abuse-hold-unprojected",
		"compute-broker-route-fault",
		"compute-chutes-uncounted",
		"compute-direct-mismatch",
		"compute-direct-substitution",
		"compute-purchase-review",
		"compute-sales-unheard",
		"compute-search-engine-closed",
		"compute-search-float-refill",
		"compute-search-not-returned",
		"compute-search-outcomes-lost",
		"compute-search-payee-changed",
		"compute-search-report-pull",
		"compute-search-volume-review",
	}; !slices.Equal(warnClasses, want) {
		t.Errorf("the rules that warn and page nobody are %v, want %v", warnClasses, want)
	}
	for _, row := range pageClasses {
		if strings.HasPrefix(row.class, "compute-") && !ruleClasses[row.class] {
			t.Errorf("%s has a row and no rule", row.class)
		}
	}
}
