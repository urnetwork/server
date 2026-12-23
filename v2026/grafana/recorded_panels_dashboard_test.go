package grafana

// The heaviest panels the 2026-12-17 dashboard audit found read Mimir
// recorded series (owner 2026-12-17: "Add recording rules"). The rules live in
// warp grafana/recording/dashboards.yml, which the Mimir ruler evaluates every
// minute; each keeps only the labels its panel uses. warp's
// TestRecordedDashboardPanelsMatchTheirRawQueries proves the same panel
// queries against the rules there; the tests here prove the dashboards read
// those queries, and that they return what the raw queries did.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// warpRecordingRules is warp grafana/recording/dashboards.yml, record name to
// expression. Change both together.
var warpRecordingRules = []struct {
	group  string
	record string
	expr   string
}{
	{"dashboards-findproviders2", "env_force_minimum_rank_mode_result_count:urnetwork_findproviders2_outcomes_total:rate5m", `sum by (env, force_minimum, rank_mode, result_count) (rate(urnetwork_findproviders2_outcomes_total[5m]))`},
	{"dashboards-findproviders2", "env_rank_mode_ip_protocol:urnetwork_findproviders2_select_requests_total:rate5m", `sum by (env, rank_mode, ip, protocol) (rate(urnetwork_findproviders2_select_requests_total[5m]))`},
	{"dashboards-findproviders2", "env_rank_mode_overflow_step_ip_protocol:urnetwork_findproviders2_select_answered_total:rate5m", `sum by (env, rank_mode, overflow_step, ip, protocol) (rate(urnetwork_findproviders2_select_answered_total[5m]))`},
	{"dashboards-findproviders2", "env_lookup_plan_served:urnetwork_findproviders2_quality_lookups_total:rate5m", `sum by (env, lookup, plan, served) (rate(urnetwork_findproviders2_quality_lookups_total[5m]))`},
	{"dashboards-url-probe-dns", "env_service_country_resolver_outcome:urnetwork_url_probe_dns_attempts_total:rate75s", `sum by (env, service, country, resolver, outcome) (rate(urnetwork_url_probe_dns_attempts_total{instance!=""}[75s]))`},
	{"dashboards-url-probe-dns-hourly", "env_service_country_resolver_outcome:urnetwork_url_probe_dns_attempts_total:increase1h", `sum by (env, service, country, resolver, outcome) (increase(urnetwork_url_probe_dns_attempts_total{instance!=""}[1h]))`},
	{"dashboards-extender-activation", "env_service_le_step:urnetwork_extender_activation_step_seconds_bucket:rate75s", `sum by (env, service, le, step) (rate(urnetwork_extender_activation_step_seconds_bucket[75s]))`},
	{"dashboards-http", "env_service_block_host_route_status:urnetwork_http_requests_total:rate75s", `sum by (env, service, block, host, route, status) (rate(urnetwork_http_requests_total{instance!=""}[75s]))`},
	{"dashboards-http", "env_service_block_host_route:urnetwork_http_request_duration_seconds_sum:rate75s", `sum by (env, service, block, host, route) (rate(urnetwork_http_request_duration_seconds_sum{instance!=""}[75s]))`},
	{"dashboards-http", "env_service_block_host_route:urnetwork_http_request_duration_seconds_count:rate75s", `sum by (env, service, block, host, route) (rate(urnetwork_http_request_duration_seconds_count{instance!=""}[75s]))`},
}

// A level:metric:operation recorded series name.
var recordedSeriesPattern = regexp.MustCompile(`[a-z_]+:urnetwork_[a-z0-9_]+:[a-z0-9]+`)

// readsRecordedSeries reports whether an expression reads a recorded series.
// Such a read is the rule's rate already summed: the checks for a raw
// per-process counter read do not apply to it, and the promtool test below
// proves it returns the raw read's values.
func readsRecordedSeries(expression string) bool {
	return recordedSeriesPattern.MatchString(expression)
}

// A panel that reads a recorded series, and the raw query it replaced.
type recordedDashboardPanel struct {
	dashboard string
	id        int
	raw       string
	recorded  string
}

var recordedDashboardPanels = []recordedDashboardPanel{
	{"providers.json", 53,
		`sum by (rank_mode, result_count) (rate(urnetwork_findproviders2_outcomes_total{env="$env",force_minimum="false"}[5m]))`,
		`sum by (rank_mode, result_count) (env_force_minimum_rank_mode_result_count:urnetwork_findproviders2_outcomes_total:rate5m{env="$env",force_minimum="false"})`},
	{"providers.json", 941,
		`sum by (rank_mode, ip, protocol) (rate(urnetwork_findproviders2_select_requests_total{env="$env"}[5m]))`,
		`sum by (rank_mode, ip, protocol) (env_rank_mode_ip_protocol:urnetwork_findproviders2_select_requests_total:rate5m{env="$env"})`},
	{"providers.json", 942,
		`sum by (rank_mode, overflow_step, ip, protocol) (rate(urnetwork_findproviders2_select_answered_total{env="$env"}[5m]))`,
		`sum by (rank_mode, overflow_step, ip, protocol) (env_rank_mode_overflow_step_ip_protocol:urnetwork_findproviders2_select_answered_total:rate5m{env="$env"})`},
	{"providers.json", 945,
		`sum by (lookup, plan, served) (rate(urnetwork_findproviders2_quality_lookups_total{env="$env"}[5m]))`,
		`sum by (lookup, plan, served) (env_lookup_plan_served:urnetwork_findproviders2_quality_lookups_total:rate5m{env="$env"})`},
	{"egress-probes.json", 177,
		`sum by (resolver, outcome) (rate(urnetwork_url_probe_dns_attempts_total{env="$env",service="taskworker",instance!="",country=~"$country"}[$__rate_interval])) * 60`,
		`sum by (resolver, outcome) (avg_over_time(env_service_country_resolver_outcome:urnetwork_url_probe_dns_attempts_total:rate75s{env="$env",service="taskworker",country=~"$country"}[$__interval])) * 60`},
	{"egress-probes.json", 178,
		`topk(15, sum by (country, resolver) (increase(urnetwork_url_probe_dns_attempts_total{env="$env",service="taskworker",instance!="",country=~"$country",resolver!="none",outcome=~"timeout|reset|error"}[1h])) / (sum by (country, resolver) (increase(urnetwork_url_probe_dns_attempts_total{env="$env",service="taskworker",instance!="",country=~"$country",resolver!="none"}[1h])) >= 100))`,
		`topk(15, sum by (country, resolver) (env_service_country_resolver_outcome:urnetwork_url_probe_dns_attempts_total:increase1h{env="$env",service="taskworker",country=~"$country",resolver!="none",outcome=~"timeout|reset|error"}) / (sum by (country, resolver) (env_service_country_resolver_outcome:urnetwork_url_probe_dns_attempts_total:increase1h{env="$env",service="taskworker",country=~"$country",resolver!="none"}) >= 100))`},
	{"extenders.json", 65,
		`histogram_quantile(0.95, sum by (le, step) (rate(urnetwork_extender_activation_step_seconds_bucket{env="$env",service="api"}[$__rate_interval])))`,
		`histogram_quantile(0.95, sum by (le, step) (avg_over_time(env_service_le_step:urnetwork_extender_activation_step_seconds_bucket:rate75s{env="$env",service="api"}[$__interval])))`},
	{"api.json", 6,
		`sum by (route, status) (rate(urnetwork_http_requests_total{env="$env",service="api",block=~"$block",host=~"$host",instance!=""}[$__rate_interval]))`,
		`sum by (route, status) (avg_over_time(env_service_block_host_route_status:urnetwork_http_requests_total:rate75s{env="$env",service="api",block=~"$block",host=~"$host"}[$__interval]))`},
	{"api.json", 10,
		`sum by (route) (rate(urnetwork_http_request_duration_seconds_sum{env="$env",service="api",block=~"$block",host=~"$host",instance!=""}[$__rate_interval])) / sum by (route) (rate(urnetwork_http_request_duration_seconds_count{env="$env",service="api",block=~"$block",host=~"$host",instance!=""}[$__rate_interval]))`,
		`sum by (route) (avg_over_time(env_service_block_host_route:urnetwork_http_request_duration_seconds_sum:rate75s{env="$env",service="api",block=~"$block",host=~"$host"}[$__interval])) / sum by (route) (avg_over_time(env_service_block_host_route:urnetwork_http_request_duration_seconds_count:rate75s{env="$env",service="api",block=~"$block",host=~"$host"}[$__interval]))`},
}

// rawEquivalent is the raw query a recorded panel query replaced, or the
// expression itself.
func rawEquivalent(expression string) string {
	for _, panel := range recordedDashboardPanels {
		if expression == panel.recorded {
			return panel.raw
		}
	}
	return expression
}

// Each heavy panel reads its recorded series, and nothing else reads one: a
// recorded read the promtool test does not cover could return other values
// than its raw query. A panel that reads a per-minute recording has a
// minimum interval of at least 1m, so $__interval is never shorter than the
// recording's step. The answers panel follows the dashboard range again: it was bounded
// to 3h only because the raw counter timed out over a day.
func TestHeavyPanelsReadTheirRecordedSeries(t *testing.T) {
	covered := map[string]bool{}
	for _, want := range recordedDashboardPanels {
		covered[want.recorded] = true
		var panel map[string]any
		for _, candidate := range auditDashboardPanels(t, want.dashboard) {
			if auditPanelId(candidate) == want.id {
				panel = candidate
			}
		}
		if panel == nil {
			t.Fatalf("%s has no panel %d", want.dashboard, want.id)
		}
		targets := auditPanelTargets(panel)
		if len(targets) != 1 || targets[0].Expr != want.recorded {
			t.Errorf("%s panel %d reads %v, want %s", want.dashboard, want.id, targets, want.recorded)
		}
		interval := auditPanelString(panel, "interval")
		if step, err := time.ParseDuration(interval); err != nil || step < time.Minute {
			t.Errorf("%s panel %d has minimum interval %q, want at least 1m", want.dashboard, want.id, interval)
		}
		if timeFrom := auditPanelString(panel, "timeFrom"); timeFrom != "" {
			t.Errorf("%s panel %d is bounded to %s; a recorded read follows the dashboard range", want.dashboard, want.id, timeFrom)
		}
		if !strings.Contains(auditPanelString(panel, "description"), "recorded series") {
			t.Errorf("%s panel %d does not say it reads a recorded series", want.dashboard, want.id)
		}
	}
	entries, err := dashboardsFs.ReadDir("dashboards")
	if err != nil {
		t.Fatal(err)
	}
	records := map[string]bool{}
	for _, rule := range warpRecordingRules {
		records[rule.record] = true
	}
	for _, entry := range entries {
		for _, panel := range auditDashboardPanels(t, entry.Name()) {
			for _, target := range auditPanelTargets(panel) {
				for _, name := range recordedSeriesPattern.FindAllString(target.Expr, -1) {
					if !records[name] {
						t.Errorf("%s panel %d reads %s, which warp does not record", entry.Name(), auditPanelId(panel), name)
					}
				}
				if readsRecordedSeries(target.Expr) && !covered[target.Expr] {
					t.Errorf("%s panel %d reads a recorded series the promtool test does not cover: %s", entry.Name(), auditPanelId(panel), target.Expr)
				}
			}
		}
	}
}

// irregularCounter is 400 samples of a counter that grows by step times 1 to 5,
// in a pattern seeded by seed, and resets once when reset is set.
func irregularCounter(step int, seed int, reset bool) string {
	values := make([]string, 400)
	total := 0
	for i := range values {
		if reset && i == 150 {
			total = 0
		} else {
			total += step * ((i*(seed+3)+seed)%5 + 1)
		}
		values[i] = fmt.Sprint(total)
	}
	return strings.Join(values, " ")
}

// cumulativeBuckets is count histogram buckets of 400 samples each: bucket b
// is bucket b-1 plus a counter of its own that grows irregularly. The last
// (+Inf) bucket adds almost nothing, so the p95 falls inside a finite bucket
// and moves with the window's rates.
func cumulativeBuckets(step int, count int) []string {
	below := make([]int, 400)
	buckets := make([]string, count)
	for b := range buckets {
		values := make([]string, 400)
		own := 0
		for i := range values {
			if b == count-1 {
				own += (i + b) % 2
			} else {
				own += step * ((i*(b+2)+b)%3 + 1)
			}
			below[i] += own
			values[i] = fmt.Sprint(below[i])
		}
		buckets[b] = strings.Join(values, " ")
	}
	return buckets
}

// Synthetic pushed series, a sample every 15 s for 100 minutes: three
// processes on two hosts, a counter reset, a series with no instance label, a
// second service and a second env, which the panels filter out.
func recordedPanelInputSeries() []map[string]string {
	series := []map[string]string{}
	add := func(name string, labels string, values string) {
		series = append(series, map[string]string{"series": name + "{" + labels + "}", "values": values})
	}
	type process struct {
		env, service, block, host, instance string
		scale                               int
	}
	processes := []process{
		{"main", "api", "beta", "edge-a", "1a", 1},
		{"main", "api", "beta", "edge-b", "2b", 2},
		{"main", "api", "g1", "edge-a", "3c", 3},
		{"local", "api", "beta", "edge-a", "4d", 5},
	}
	// increments per 15 s step that vary from step to step, so a rule over
	// another window than its panel's answers differently, and are distinct
	// per series, so no two answers tie
	values := func(process process, offset int, reset bool) string {
		return irregularCounter(process.scale*7+offset, offset, reset)
	}
	for _, p := range processes {
		base := fmt.Sprintf(`env="%s",service="%s",block="%s",host="%s",instance="%s"`, p.env, p.service, p.block, p.host, p.instance)
		offset := 0
		next := func() int { offset++; return offset }
		for _, rankMode := range []string{"quality", "online"} {
			for _, resultCount := range []string{"0", "1", "many"} {
				for _, forceMinimum := range []string{"false", "true"} {
					for _, callerCountry := range []string{"US", "DE"} {
						add("urnetwork_findproviders2_outcomes_total", base+fmt.Sprintf(`,rank_mode="%s",result_count="%s",force_minimum="%s",caller_country="%s"`, rankMode, resultCount, forceMinimum, callerCountry), values(p, next(), resultCount == "1" && p.instance == "2b"))
					}
				}
			}
			for _, ip := range []string{"ipv4", "dualstack"} {
				for _, protocol := range []string{"any", "h3"} {
					add("urnetwork_findproviders2_select_requests_total", base+fmt.Sprintf(`,rank_mode="%s",ip="%s",protocol="%s"`, rankMode, ip, protocol), values(p, next(), false))
					for _, overflowStep := range []string{"0", "1"} {
						add("urnetwork_findproviders2_select_answered_total", base+fmt.Sprintf(`,rank_mode="%s",overflow_step="%s",ip="%s",protocol="%s"`, rankMode, overflowStep, ip, protocol), values(p, next(), overflowStep == "1" && p.instance == "1a"))
					}
				}
			}
		}
		for _, lookup := range []string{"window", "find"} {
			for _, plan := range []string{"free", "pro"} {
				for _, served := range []string{"quality", "substituted"} {
					add("urnetwork_findproviders2_quality_lookups_total", base+fmt.Sprintf(`,lookup="%s",plan="%s",served="%s"`, lookup, plan, served), values(p, next(), false))
				}
			}
		}
		for _, route := range []string{"/auth/login", "/network/find-providers2"} {
			for _, status := range []string{"200", "500"} {
				add("urnetwork_http_requests_total", base+fmt.Sprintf(`,route="%s",status="%s"`, route, status), values(p, next(), route == "/auth/login" && p.instance == "3c"))
			}
			add("urnetwork_http_request_duration_seconds_sum", base+fmt.Sprintf(`,route="%s"`, route), values(p, next(), false))
			add("urnetwork_http_request_duration_seconds_count", base+fmt.Sprintf(`,route="%s"`, route), values(p, 20*next(), false))
		}
		for _, step := range []string{"dial", "auth"} {
			// cumulative buckets: each le holds the one below and more
			buckets := cumulativeBuckets(p.scale*3+len(step), 4)
			for i, le := range []string{"0.1", "1", "10", "+Inf"} {
				add("urnetwork_extender_activation_step_seconds_bucket", base+fmt.Sprintf(`,step="%s",le="%s"`, step, le), buckets[i])
			}
		}
		taskworker := fmt.Sprintf(`env="%s",service="taskworker",block="%s",host="%s",instance="%s"`, p.env, p.block, p.host, p.instance)
		for _, country := range []string{"US", "DE", "BR"} {
			for _, resolver := range []string{"system", "doh", "none"} {
				for _, outcome := range []string{"ok", "timeout", "error"} {
					rate := values(p, next(), country == "DE" && outcome == "ok" && p.instance == "1a")
					if country == "BR" {
						// under 100 tries an hour: the share panel leaves it out
						rate = "0+0.05x400"
					}
					add("urnetwork_url_probe_dns_attempts_total", taskworker+fmt.Sprintf(`,country="%s",resolver="%s",outcome="%s"`, country, resolver, outcome), rate)
				}
			}
		}
	}
	// a process that published no instance label, which the per-process
	// panels leave out
	add("urnetwork_http_requests_total", `env="main",service="api",block="beta",host="edge-a",route="/auth/login",status="200"`, "0+1000x400")
	add("urnetwork_url_probe_dns_attempts_total", `env="main",service="taskworker",block="beta",host="edge-a",country="US",resolver="doh",outcome="timeout"`, "0+1000x400")
	// another service's routes
	add("urnetwork_http_requests_total", `env="main",service="connect",block="beta",host="edge-a",instance="5e",route="/auth/login",status="200"`, "0+300x400")
	add("urnetwork_http_request_duration_seconds_sum", `env="main",service="connect",block="beta",host="edge-a",instance="5e",route="/auth/login"`, "0+300x400")
	add("urnetwork_http_request_duration_seconds_count", `env="main",service="connect",block="beta",host="edge-a",instance="5e",route="/auth/login"`, "0+30x400")
	return series
}

// Each recorded panel, as the dashboard reads it, returns the series and
// values of the raw query it replaced, at the panels' default step (a 1m
// minimum interval: $__interval 1m and $__rate_interval 75s), with the
// template variables at All and at one value. The evaluation times fall on
// the rule evaluations, as the recorded samples' times do on Mimir.
func TestRecordedPanelsReturnTheirRawQueriesValues(t *testing.T) {
	promtool := os.Getenv("URNETWORK_PROMTOOL")
	if promtool == "" {
		t.Skip("no promtool; set URNETWORK_PROMTOOL")
	}
	groups := []map[string]any{}
	for _, rule := range warpRecordingRules {
		if len(groups) == 0 || groups[len(groups)-1]["name"] != rule.group {
			groups = append(groups, map[string]any{"name": rule.group, "interval": "1m", "rules": []map[string]string{}})
		}
		group := groups[len(groups)-1]
		group["rules"] = append(group["rules"].([]map[string]string), map[string]string{"record": rule.record, "expr": rule.expr})
	}
	rules, err := yaml.Marshal(map[string]any{"groups": groups})
	if err != nil {
		t.Fatal(err)
	}
	variableSets := []map[string]string{
		{"$env": "main", "$country": ".*", "$block": ".*", "$host": ".*"},
		{"$env": "main", "$country": "DE", "$block": "beta", "$host": "edge-a"},
	}
	expand := func(expr string, variables map[string]string) string {
		replacements := []string{"$__rate_interval", "75s", "$__interval", "1m"}
		for name, value := range variables {
			replacements = append(replacements, name, value)
		}
		return strings.NewReplacer(replacements...).Replace(expr)
	}
	exprTests := []map[string]any{}
	for _, want := range recordedDashboardPanels {
		var dashboardExpr string
		for _, panel := range auditDashboardPanels(t, want.dashboard) {
			if auditPanelId(panel) == want.id && len(auditPanelTargets(panel)) == 1 {
				dashboardExpr = auditPanelTargets(panel)[0].Expr
			}
		}
		if !readsRecordedSeries(dashboardExpr) {
			t.Fatalf("%s panel %d reads no recorded series: %q", want.dashboard, want.id, dashboardExpr)
		}
		for _, variables := range variableSets {
			raw := expand(want.raw, variables)
			recorded := expand(dashboardExpr, variables)
			for _, evalTime := range []string{"65m", "80m", "97m"} {
				exprTests = append(exprTests,
					map[string]any{"expr": fmt.Sprintf("count(%s) > bool 0", recorded), "eval_time": evalTime, "exp_samples": []map[string]any{{"labels": "{}", "value": 1}}},
					map[string]any{"expr": fmt.Sprintf("count(%s) - count(%s)", raw, recorded), "eval_time": evalTime, "exp_samples": []map[string]any{{"labels": "{}", "value": 0}}},
					map[string]any{"expr": fmt.Sprintf("(%s) unless (%s)", raw, recorded), "eval_time": evalTime, "exp_samples": []map[string]any{}},
					map[string]any{"expr": fmt.Sprintf("abs((%s) - (%s)) > 1e-9 * abs(%s) + 1e-12", raw, recorded, raw), "eval_time": evalTime, "exp_samples": []map[string]any{}},
				)
			}
		}
	}
	tests, err := yaml.Marshal(map[string]any{
		"rule_files":          []string{"rules.yml"},
		"evaluation_interval": "1m",
		"tests": []map[string]any{{
			"name":             "recorded panels",
			"interval":         "15s",
			"input_series":     recordedPanelInputSeries(),
			"promql_expr_test": exprTests,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "rules.yml"), rules, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "tests.yml"), tests, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, promtool, "test", "rules", "tests.yml")
	command.Dir = directory
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("promtool: %v\n%s", err, output)
	}
}

// dashboardRawExpressions is dashboardExpressions with each recorded read
// replaced by the raw query it records.
func dashboardRawExpressions(dashboard testDashboard) []string {
	expressions := dashboardExpressions(dashboard)
	for i, expression := range expressions {
		expressions[i] = rawEquivalent(expression)
	}
	return expressions
}
