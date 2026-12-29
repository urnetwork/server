package monitor

// Every kind of urnetwork_compute_alarms_total reaches a rule of §33's families, or stands here with the reason it has
// none. The kinds are read from the code that raises them, the broker's, the ledger's, searchsigner's, api's and
// taskworker's, so a new alarm fails here until somebody decides who hears it.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The directories whose code raises the counter, from this package's.
var computeAlarmSourceDirectories = []string{
	"../../sidecar/computeservice", "../../sidecar/controller", "../../sidecar/searchsigner", "../controller", "../taskworker",
}

// Where a server process installs a compute job.
var computeAlarmHostDirectories = []string{"../api", "../computehost", "../controller", "../searchsignerhost", "../taskworker"}

// Why a kind has no rule.
type computeAlarmWithoutRule struct {
	reason string
	// What installs the only code that raises it, which no server process calls: once one does, the kind needs its rule.
	uninstalled string
}

var computeAlarmsWithoutRule = map[string]*computeAlarmWithoutRule{
	"search_screen_stale":      {reason: "the lists' age gauge pages as compute-search-screen-stale"},
	"search_signer_day_check":  {reason: "the unbalanced day's gauge pages as compute-search-unattributed"},
	"search_unattributed":      {reason: "the day's gauges page as compute-search-unattributed"},
	"search_float_low":         {reason: "the payer balance's gauge pages as compute-search-float-low, at the same $25"},
	"search_day_gap":           {reason: "the day's gauges page as compute-search-unattributed"},
	"direct_usd_topup":         {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdTopUpJob"},
	"direct_usd_uncredited":    {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdTopUpJob"},
	"direct_usd_credit_short":  {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdTopUpJob"},
	"direct_usd_gamma":         {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdTopUpJob"},
	"direct_usd_balance":       {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdTopUpJob"},
	"direct_usd_usage_missing": {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdReconcileDay"},
	"direct_usd_review":        {reason: "no process installs Partner P's dollar account", uninstalled: "NewComputeDirectUsdReconcileDay"},
}

// A constant that names a kind, exported or not.
var computeAlarmConstant = regexp.MustCompile(`^([cC]ompute|SearchSigner)Alarm[A-Z]`)

// directory's files but its tests.
func computeAlarmSources(t *testing.T, directory string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(directory, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	paths = slices.DeleteFunc(paths, func(path string) bool { return strings.HasSuffix(path, "_test.go") })
	if len(paths) == 0 {
		t.Fatalf("%s holds no source", directory)
	}
	return paths
}

// The kinds file raises: each constant that names one, and each literal an alarm call is given.
func computeAlarmKindsIn(file *ast.File) []string {
	kinds := []string{}
	add := func(expression ast.Expr) {
		if literal, ok := expression.(*ast.BasicLit); ok && literal.Kind == token.STRING {
			if kind, err := strconv.Unquote(literal.Value); err == nil {
				kinds = append(kinds, kind)
			}
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.ValueSpec:
			for i, name := range node.Names {
				if computeAlarmConstant.MatchString(name.Name) && i < len(node.Values) {
					add(node.Values[i])
				}
			}
		case *ast.CallExpr:
			called, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			counter, _ := called.X.(*ast.SelectorExpr)
			switch {
			case strings.EqualFold(called.Sel.Name, "alarm") && 0 < len(node.Args):
				add(node.Args[0])
			case called.Sel.Name == "Add" && counter != nil && counter.Sel.Name == "alarms" && len(node.Args) == 2:
				add(node.Args[1])
			}
		}
		return true
	})
	return kinds
}

// Every alarm kind that the compute sources raise is one that a rule of the monitor selects, and no rule waits for a kind
// that nothing raises.
func TestEveryComputeAlarmKindHasItsRule(t *testing.T) {
	raised := map[string]string{}
	for _, directory := range computeAlarmSourceDirectories {
		for _, path := range computeAlarmSources(t, directory) {
			if strings.HasPrefix(directory, "../") && !strings.HasPrefix(directory, "../../") && !strings.HasPrefix(filepath.Base(path), "compute") {
				// server's packages hold other services' alarms beside compute's
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range computeAlarmKindsIn(file) {
				raised[kind] = path
			}
		}
	}
	// one of each way a kind is written: a literal, a counter's own, a constant, the signer's and api's
	for _, kind := range []string{"dispute_page", "search_report_pull", "rollup_day", "search_signer_store", "purchase_mismatch"} {
		if raised[kind] == "" {
			t.Fatalf("the scan of the sources missed %s: it found %v", kind, slices.Sorted(maps.Keys(raised)))
		}
	}

	rules := map[string]string{}
	settings := DefaultComputeMonitorSettings()
	selector := regexp.MustCompile(computeMetricAlarms + `\{[^}]*kind=~"([^"]+)"`)
	for _, family := range computeTestFamilies() {
		for _, rule := range family.rules {
			if rule.expressions == nil {
				// its values come from what the monitor read itself: it reads no alarm
				continue
			}
			for _, expression := range rule.expressions("synthetic", settings) {
				// a count names its selector at the window's end and at its start: one reading of the kinds
				read := map[string]bool{}
				for _, match := range selector.FindAllStringSubmatch(expression, -1) {
					if read[match[1]] {
						continue
					}
					read[match[1]] = true
					for _, kind := range strings.Split(match[1], "|") {
						if other := rules[kind]; other != "" {
							t.Errorf("%s reaches %s and %s", kind, other, rule.class)
						}
						rules[kind] = rule.class
					}
				}
			}
		}
	}
	catalog, err := os.ReadFile("SIGNALS.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(catalog), "\n## 33. Compute ")
	section, _, _ = strings.Cut(section, "\n## ")
	for _, kind := range slices.Sorted(maps.Keys(raised)) {
		without := computeAlarmsWithoutRule[kind]
		switch class := rules[kind]; {
		case class == "" && without == nil:
			t.Errorf("%s raises %s, which no rule reads: give it one in its family, or its reason here", raised[kind], kind)
		case class != "" && without != nil:
			t.Errorf("%s reaches %s and has a reason to have no rule", kind, class)
		case class != "" && !strings.Contains(section, "`"+kind+"`"):
			t.Errorf("SIGNALS.md §33 does not name %s", kind)
		}
	}
	for kind, without := range computeAlarmsWithoutRule {
		if raised[kind] == "" {
			t.Errorf("%s has a reason to have no rule, and nothing raises it", kind)
		}
		if without.uninstalled == "" {
			continue
		}
		for _, directory := range computeAlarmHostDirectories {
			for _, path := range computeAlarmSources(t, directory) {
				source, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(source), "."+without.uninstalled+"(") {
					t.Errorf("%s calls %s: %s needs its rule now", path, without.uninstalled, kind)
				}
			}
		}
	}
}

// Each kind given its own class reaches it at the first alarm, and pages or warns as its class does, with the page's
// row holding the same action.
func TestComputeAlarmsReachTheirClass(t *testing.T) {
	families := map[string]*computeFamily{}
	for _, family := range computeTestFamilies() {
		families[family.family] = family
	}
	for _, c := range []struct {
		family string
		class  string
		kinds  []string
		pages  bool
	}{
		{family: computeFamilyLedger, class: "compute-suspend-missed", kinds: []string{"suspend_listener", "abuse_hold_listener"}, pages: true},
		{family: computeFamilyLedger, class: "compute-sales-unheard", kinds: []string{"sales_questions"}, pages: true},
		{family: computeFamilyLedger, class: "compute-notice-unowed", kinds: []string{"notice_unowed"}, pages: true},
		{family: computeFamilyLedger, class: "compute-abuse-hold-unprojected", kinds: []string{"abuse_hold_projection"}},
		{family: computeFamilyLedger, class: "compute-purchase-review", kinds: []string{
			"purchase_flagged", "purchase_refused", "purchase_mismatch", "purchase_refund_partial", "purchase_dispute_won",
			"purchase_card_detached", "purchase_closed_refunded", "paygo_setup_unused",
		}},
		{family: computeFamilyLedger, class: "compute-broker-route-fault", kinds: []string{"refusal_code", "hijack_route", "stream_route", "stream_deadline"}},
		{family: computeFamilyProviders, class: "compute-chutes-uncounted", kinds: []string{"chutes_usage"}},
		{family: computeFamilyProviders, class: "compute-dispute-day", kinds: []string{"dispute_page"}, pages: true},
		{family: computeFamilyProviders, class: "compute-provider-balance-unpaged", kinds: []string{"compute_provider_balance"}, pages: true},
		{family: computeFamilyEnclaves, class: "compute-enclave-room-unknown", kinds: []string{"enclave_room_unknown"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-admissions-persistent", kinds: []string{"search_admissions_persistent"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-sanctions-unrecorded", kinds: []string{"search_sanctions_record_write", "search_out_of_band_unknown"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-report-conflict", kinds: []string{"search_report_conflict", "search_signer_report"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-signer-store", kinds: []string{"search_signer_store"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-signer-policy", kinds: []string{"search_signer_policy"}, pages: true},
		{family: computeFamilySearch, class: "compute-search-float-refill", kinds: []string{"search_float_refill"}},
		{family: computeFamilySearch, class: "compute-search-not-returned", kinds: []string{"search_claim_drop", "search_release", "search_rate_refund", "search_signer_ticket"}},
		{family: computeFamilySearch, class: "compute-search-report-pull", kinds: []string{"search_report_pull"}},
		{family: computeFamilySearch, class: "compute-search-outcomes-lost", kinds: []string{"search_outcomes", "search_outcomes_lost", "search_outcomes_dropped"}},
	} {
		family, settings := families[c.family], computeTestSettings(c.family)
		i := slices.IndexFunc(family.rules, func(rule *computeRule) bool { return rule.class == c.class })
		if i < 0 || !strings.Contains(family.rules[i].expressions("main", settings)["alarms"], `kind=~"`+strings.Join(c.kinds, "|")+`"`) {
			t.Fatalf("no rule of %s reads %v", c.class, c.kinds)
		}
		for alarms, healthy := range map[float64]bool{0: true, 1: false} {
			findings := computeFamilyJudge(family, settings, []*sidecarStorageSample{
				computeTestLive(), computeTestSample(c.class, "alarms", alarms, nil),
			})
			found, ok := computeTestFindings(findings, c.class)["compute"]
			if !ok || found.healthy != healthy || found.unobservable || (found.tier == tierPage) != c.pages {
				t.Fatalf("%s at %v alarms found %+v", c.class, alarms, found)
			}
			if row, pages := pageClassOf(c.class); pages != c.pages || pages && !healthy && row.action != found.action {
				t.Errorf("%s pages %t with %+v", c.class, pages, row)
			}
		}
	}
}
