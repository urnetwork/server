// The sidecar dashboards must use the publishing service, preserve only
// bounded dimensions and keep worker snapshots separate from event counts.
package grafana

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A publisher and the dimensions left after aggregation. An empty service
// covers code shared by multiple hosts. Each shape has a distinct probe.
type sidecarDashboardSignal struct {
	name       string
	service    string
	dimensions string
	shape      string
}

// Probe every target with replica and out-of-scope samples. The application
// inventory alone accepts substrings, including an unused histogram suffix.
func TestSidecarOperationsDashboards(t *testing.T) {
	for _, group := range []struct {
		domain  string
		signals []sidecarDashboardSignal
	}{
		{"access", []sidecarDashboardSignal{
			{"auth_child_admin_calls_total", "api", "refusal result", "hour"},
			{"auth_client_admin_lookup_errors_total", "api", "", "increase"},
			{"auth_role_permission_refusals_total", "api", "permission", "hour"},
			{"internal_gate_refusals_total", "api", "refusal", "hour"},
			{"auth_limited_sign_in_refusals_total", "api", "cause", "hour"},
			{"config_log_appends_total", "api", "kind outcome", "hour"},
			{"sidecar_rev_writes_total", "api", "outcome", "hour"},
			{"sidecar_rev_deletes_total", "taskworker", "", "increase"},
			{"config_log_p0_bytes_total", "api", "", "bytes"},
			{"sidecar_rev_p0_bytes_total", "api", "", "bytes"},
			{"acl_head_forks_total", "", "service", "increase"},
			{"sidecar_publishers_started_total", "connect", "", "rate"},
			{"sidecar_publisher_settings_refused_total", "connect", "", "rate"},
			{"key_events_dispatched_sidecar_push_total", "connect", "", "rate"},
			{"key_events_dispatched_acl_version_total", "connect", "", "rate"},
			{"acl_ack_delay_seconds", "api", "", "quantile"},
			{"connect_front_dns_refused_total", "connect", "family", "hour"},
			{"monitor_dns_propagation_total", "monitor", "result", "hour"},
			{"monitor_tlsedge_warm_setup_overhead_seconds", "monitor", "", "share"},
			{"sidecar_switches_revision", "", "service revision", "processes"},
			{"filecluster_deletes_withheld", "", "cluster", "snapshot"},
		}},
		{"abuse", []sidecarDashboardSignal{
			{"abuse_review_overdue", "taskworker", "", "snapshot"},
			{"abuse_legal_requests_overdue", "taskworker", "", "snapshot"},
			{"abuse_holds", "taskworker", "kind state", "snapshot"},
			{"abuse_intake_reports_total", "", "service result", "hour"},
			{"abuse_report_joins_total", "", "result", "hour"},
			{"abuse_case_reports_total", "", "result", "hour"},
			{"abuse_action_steps_total", "", "step result", "hour"},
			{"abuse_notices_total", "", "class result", "hour"},
			{"abuse_scan_runs_total", "taskworker", "scan result", "hour"},
			{"abuse_scan_hits_total", "taskworker", "scan result", "hour"},
			{"abuse_feed_cuts_total", "taskworker", "bound", "hour"},
			{"abuse_mail_items_total", "taskworker", "kind result", "hour"},
		}},
		{"billing", []sidecarDashboardSignal{
			{"quota_rate_fail_open_total", "", "service", "rate"},
			{"quota_over_limit_stale_total", "", "service", "rate"},
			{"quota_over_limit_truncated_total", "", "service", "rate"},
			{"quota_escrow_draw_order_off_refused_total", "", "service", "increase"},
			{"quota_stored_drift_bytes_total", "", "service", "bytes"},
			{"quota_reconcile_corrected_total", "taskworker", "field", "hour"},
			{"quota_reconcile_over_limit_total", "taskworker", "limit_key", "hour"},
			{"quota_unbilled_bytes_total", "", "meter", "bytes"},
			{"quota_lease_unbilled_bytes_total", "", "meter", "bytes"},
			{"service_debit_flush_total", "taskworker", "result", "rate"},
			{"service_debit_oldest_seconds", "taskworker", "state", "age"},
			{"quota_downgrade_total", "taskworker", "effect", "hour"},
			{"downgrade_grace_warnings_total", "taskworker", "kind lead result", "hour"},
			{"downgrade_grace_networks", "taskworker", "state", "snapshot"},
			{"downgrade_grace_overdue", "taskworker", "reason", "snapshot"},
			{"stripe_meter_sends_total", "taskworker", "meter outcome", "hour"},
			{"stripe_meter_unsent_total", "taskworker", "meter reason", "hour"},
			{"stripe_meter_near_finalization_total", "taskworker", "", "increase"},
			{"stripe_meter_audit_days_total", "taskworker", "meter result", "hour"},
			{"compute_notices_total", "", "kind result", "hour"},
			{"plan_end_networks", "taskworker", "standing", "snapshot"},
			{"plan_end_held_networks", "taskworker", "reason", "snapshot"},
			{"plan_end_bytes", "taskworker", "standing", "stored"},
		}},
	} {
		t.Run(group.domain, func(t *testing.T) {
			dashboard := readTestDashboard(t, "sidecar-"+group.domain+".json")
			if slices.Contains(dashboard.Tags, PublicTag) || slices.Contains(dashboard.Tags, UnlistedTag) {
				t.Fatal("operational details must stay authenticated")
			}
			if len(dashboard.Templating.List) != 1 {
				t.Fatal("expected one environment selector")
			}
			selector, _ := dashboard.Templating.List[0].(map[string]any)
			if selector["name"] != "env" || selector["multi"] != false || selector["includeAll"] != false || selector["query"] != "label_values(go_goroutines, env)" {
				t.Fatal("select exactly one environment independently of which services are up")
			}
			for _, panel := range auditDashboardPanels(t, "sidecar-"+group.domain+".json") {
				if panel["type"] == "row" {
					continue
				}
				source, _ := panel["datasource"].(map[string]any)
				if source["type"] != "prometheus" || source["uid"] != "warp-mimir" {
					t.Fatalf("%q must query the internal Mimir datasource", panel["title"])
				}
			}
			if len(dashboardExpressions(dashboard)) != len(group.signals) {
				t.Fatal("review the scope and dimensions of every operational query")
			}
			var tests []map[string]any
			for _, signal := range group.signals {
				tests = append(tests, signal.probe(t, dashboard))
			}
			runDashboardPromqlTests(t, "sidecar-"+group.domain, tests)
		})
	}
}

// Locate the exact metric in a visible panel and ensure the legend names
// its bounded dimensions. The promtool probe below checks the returned labels.
func (self sidecarDashboardSignal) query(t *testing.T, dashboard testDashboard, unit string) string {
	t.Helper()
	metric := regexp.MustCompile(`\burnetwork_` + self.name + `(?:_bucket|_count)?\{`)
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			if !metric.MatchString(target.Expr) {
				continue
			}
			if panel.Type != "timeseries" || panel.Description == "" || panel.FieldConfig.Defaults.Unit != unit || target.RefId == "" || target.LegendFormat == "" || target.Instant {
				t.Fatalf("%s needs a described %s time series with a legend", self.name, unit)
			}
			for _, key := range strings.Fields(self.dimensions) {
				if !strings.Contains(target.LegendFormat, "{{"+key+"}}") {
					t.Fatalf("%s legend omits %s", self.name, key)
				}
			}
			serviceMatcher := `service!=""`
			if self.service != "" {
				serviceMatcher = fmt.Sprintf("service=%q", self.service)
			}
			if !strings.Contains(target.Expr, serviceMatcher) {
				t.Fatalf("%s must scope its observations with %s", self.name, serviceMatcher)
			}
			return strings.NewReplacer("$env", "synthetic", "$__rate_interval", "5m").Replace(target.Expr)
		}
	}
	t.Fatalf("missing %s", self.name)
	return ""
}

// Test a restart on one producer, a new label set, competing snapshots and
// histogram bounds. Exclude other environments, non-instance aggregates and
// processes that import the collector but do not publish the observation.
func (self sidecarDashboardSignal) probe(t *testing.T, dashboard testDashboard) map[string]any {
	t.Helper()
	service := self.service
	if service == "" {
		service = "api"
	}
	var labels []string
	for _, key := range strings.Fields(self.dimensions) {
		value := key + "-sample"
		switch key {
		case "service":
			value = service
		case "revision":
			// the query's own label: the value that the processes read
			value = "8"
		}
		labels = append(labels, fmt.Sprintf("%s=%q", key, value))
	}
	var samples []map[string]string
	add := func(suffix, extra, instance, env, source, values string) {
		fields := []string{fmt.Sprintf(`env=%q,service=%q,instance=%q,host=%q`, env, source, instance, "host-"+instance)}
		for _, label := range labels {
			if !strings.HasPrefix(label, "service=") && !strings.HasPrefix(label, "revision=") {
				fields = append(fields, label)
			}
		}
		switch self.name {
		case "auth_child_admin_calls_total", "auth_role_permission_refusals_total", "internal_gate_refusals_total", "auth_limited_sign_in_refusals_total":
			fields = append(fields, `route="synthetic-route"`)
		case "connect_front_dns_refused_total":
			fields = append(fields, `interface="synthetic-iface"`)
		case "service_debit_oldest_seconds":
			fields = append(fields, `shard="0"`)
		}
		samples = append(samples, map[string]string{
			"series": "urnetwork_" + self.name + suffix + "{" + strings.Join(fields, ",") + extra + "}",
			"values": values,
		})
	}
	unit := "short"
	want := float64(0)
	var more []map[string]any
	switch self.shape {
	case "processes":
		// two processes at one revision, and one that stayed behind
		add("", "", "first", "synthetic", service, "8x60")
		add("", "", "second", "synthetic", service, "8x60")
		add("", "", "behind", "synthetic", service, "4x60")
		want = 2
		more = append(more, map[string]any{"labels": fmt.Sprintf("{service=%q,revision=%q}", service, "4"), "value": 1})
	case "snapshot", "age", "stored":
		switch self.shape {
		case "age":
			unit = "s"
		case "stored":
			unit = "decbytes"
		}
		add("", "", "first", "synthetic", service, "4x60")
		add("", "", "second", "synthetic", service, "8x60")
		want = 8
	case "quantile":
		unit = "s"
		add("_bucket", `,le="1"`, "first", "synthetic", service, "0+60x60")
		add("_bucket", `,le="+Inf"`, "first", "synthetic", service, "0+60x60")
		want = 0.95
	case "share":
		unit = "percentunit"
		add("_bucket", `,le="0.3"`, "first", "synthetic", service, "0+45x60")
		add("_count", "", "first", "synthetic", service, "0+60x60")
		want = 0.75
	case "rate", "bytes", "hour", "increase":
		add("", "", "first", "synthetic", service, "0+60x60")
		add("", "", "second", "synthetic", service, "0+120x57 120+120x2")
		switch self.shape {
		case "hour":
			add("", "", "new", "synthetic", service, "_x58 4 4")
			want = 10804
		case "increase":
			want = 10800
		case "rate":
			unit, want = "ops", 3
		case "bytes":
			unit, want = "Bps", 3
		}
	default:
		t.Fatalf("unknown observation %s", self.shape)
	}
	suffix, extra := "", ""
	switch self.shape {
	case "quantile":
		suffix, extra = "_bucket", `,le="1"`
	case "share":
		suffix = "_count"
	}
	add(suffix, extra, "first", "other", service, "0+1000x60")
	add(suffix, extra, "", "synthetic", service, "0+1000x60")
	if self.service != "" {
		add(suffix, extra, "first", "synthetic", "other", "0+1000x60")
	}
	return map[string]any{
		"name":         self.name,
		"interval":     "1m",
		"input_series": samples,
		"promql_expr_test": []map[string]any{{
			"expr":        self.query(t, dashboard, unit),
			"eval_time":   "1h",
			"exp_samples": append([]map[string]any{{"labels": "{" + strings.Join(labels, ",") + "}", "value": want}}, more...),
		}},
	}
}
