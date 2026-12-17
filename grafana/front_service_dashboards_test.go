// The lb_alt front, connect, services overview and service logs dashboards,
// with each panel run the way Grafana runs it over the dashboard's default
// range (DASHAUDIT 12-17). The panels below either failed to load or showed
// something other than what their titles say.
package grafana

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The lb_alt dashboard's response header time panel.
const lbAltResponseHeaderPanel = 2

// The lb_alt dashboard's share of api and connect TCP handshakes using ECH.
const lbAltEchSharePanel = 35

// The services overview's services-edge CPU stat.
const servicesEdgeCpuPanel = 19

// The service logs dashboard's log volume panel.
const serviceLogsVolumePanel = 1

// A quantile over the front's response header histogram reads all 17 buckets
// of every upstream service, protocol, status class, upstream block and front
// process. Over the lb_alt dashboard's 6 h default that passed Mimir's
// per-query chunk limit, so the panel answered an error instead of a chart.
// Every read of the histogram's buckets pins one bucket, no panel reads a
// quantile of it, and the panel charts the mean from the sum and count.
func TestLbAltFrontResponseHeaderHistogramIsReadOneBucketAtATime(t *testing.T) {
	dashboard := readTestDashboard(t, "lbalt.json")
	const bucket = "urnetwork_front_response_header_seconds_bucket"
	oneBucket := regexp.MustCompile(bucket + `\{[^}]*\ble="[^"]+"[^}]*\}`)
	for _, expression := range dashboardExpressions(dashboard) {
		if !strings.Contains(expression, bucket) {
			continue
		}
		if strings.Contains(expression, "histogram_quantile") {
			t.Errorf("lb_alt reads a quantile of the front response header histogram: %s", expression)
		}
		if strings.Count(expression, bucket) != len(oneBucket.FindAllString(expression, -1)) {
			t.Errorf("lb_alt reads every bucket of the front response header histogram: %s", expression)
		}
	}

	panel := dashboardPanelById(dashboard, lbAltResponseHeaderPanel)
	if panel == nil || len(panel.Targets) != 2 {
		t.Fatal("lb_alt is missing its response header time panel")
	}
	for _, family := range []string{"urnetwork_front_response_header_seconds_sum", "urnetwork_front_response_header_seconds_count"} {
		if !strings.Contains(panel.Targets[0].Expr, family) {
			t.Errorf("the response header mean does not read %s: %s", family, panel.Targets[0].Expr)
		}
	}
	// the share over 1 s is a fraction beside the mean's seconds
	share := map[string]string{}
	for _, override := range panel.FieldConfig.Overrides {
		if override.Matcher.Options != panel.Targets[1].RefId {
			continue
		}
		for _, property := range override.Properties {
			var value string
			if err := json.Unmarshal(property.Value, &value); err == nil {
				share[property.Id] = value
			}
		}
	}
	if share["unit"] != "percentunit" || share["custom.axisPlacement"] != "right" {
		t.Errorf("the share over 1 s is not a fraction on the right axis: %v", share)
	}
}

// Panel 2's own expressions, evaluated by promtool: requests summed over the
// front processes, 1xx and no-response requests left out, another env
// ignored, and an upstream with no requests left out rather than charted as
// NaN.
func TestLbAltFrontResponseHeaderPanelChartsMeanAndShareOverOneSecond(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "lbalt.json"), lbAltResponseHeaderPanel)
	if panel == nil || len(panel.Targets) != 2 {
		t.Fatal("lb_alt is missing its response header time panel")
	}

	// a counter that grows by step a minute, one sample a minute
	series := func(family string, env string, instance string, upstream string, statusClass string, extra string, step int) map[string]string {
		return map[string]string{
			"series": fmt.Sprintf(`urnetwork_front_response_header_seconds_%s{env=%q,service="connect",block="g1",host="synthetic-host",instance=%q,upstream_service=%q,protocol="http1",status_class=%q,upstream_block="g1"%s}`, family, env, instance, upstream, statusClass, extra),
			"values": fmt.Sprintf("0+%dx40", step),
		}
	}
	request := func(env string, instance string, upstream string, statusClass string, count int, sum int, underOneSecond int) []map[string]string {
		return []map[string]string{
			series("count", env, instance, upstream, statusClass, "", count),
			series("sum", env, instance, upstream, statusClass, "", sum),
			series("bucket", env, instance, upstream, statusClass, `,le="1.024"`, underOneSecond),
			series("bucket", env, instance, upstream, statusClass, `,le="+Inf"`, count),
		}
	}
	inputs := slices.Concat(
		// two front processes: 8 requests a minute, 8 s of waiting, 4 over 1 s
		request("synthetic", "front-1", "api", "2xx", 4, 2, 3),
		request("synthetic", "front-2", "api", "2xx", 4, 6, 1),
		request("synthetic", "front-1", "connect", "2xx", 10, 1, 10),
		// left out: informational responses, and requests with no response
		request("synthetic", "front-1", "connect", "1xx", 100, 100, 0),
		request("synthetic", "front-1", "connect", "none", 100, 100, 0),
		// no requests
		request("synthetic", "front-1", "mcp", "2xx", 0, 0, 0),
		// another env
		request("other", "front-1", "api", "2xx", 1, 100, 0),
	)
	variables := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`, "$__rate_interval", "5m")
	fixture, err := json.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests": []map[string]any{{
			"name":         "lb_alt response header time",
			"interval":     "1m",
			"input_series": inputs,
			"promql_expr_test": []map[string]any{
				{"expr": variables.Replace(panel.Targets[0].Expr), "eval_time": "30m", "exp_samples": []map[string]any{
					{"labels": `{upstream_service="api"}`, "value": 1},
					{"labels": `{upstream_service="connect"}`, "value": 0.1},
				}},
				{"expr": variables.Replace(panel.Targets[1].Expr), "eval_time": "30m", "exp_samples": []map[string]any{
					{"labels": `{upstream_service="api"}`, "value": 0.5},
					{"labels": `{upstream_service="connect"}`, "value": 0},
				}},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lbalt-response-header.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("response header panel evaluation: %v\n%s", err, output)
	}
}

// The front counts an accepted ECH handshake in a series it creates at the
// first one, so before any client's ECH is accepted the share's numerator has
// no series, and a plain division charted no data where the share is 0.
func TestLbAltEchShareReadsZeroBeforeTheFirstAcceptedHandshake(t *testing.T) {
	promtool, ctx := proxyTestPromtool(t)
	panel := dashboardPanelById(readTestDashboard(t, "lbalt.json"), lbAltEchSharePanel)
	if panel == nil || len(panel.Targets) != 1 {
		t.Fatal("lb_alt is missing its ECH share panel")
	}
	expression := strings.NewReplacer(`"$env"`, `"synthetic"`, `"$block"`, `".*"`, `"$host"`, `".*"`, "$__rate_interval", "5m").Replace(panel.Targets[0].Expr)

	labels := `env="synthetic",service="connect",block="g1",host="synthetic-host",instance="front-1"`
	handshakes := []map[string]string{
		{"series": `urnetwork_connect_front_tls_handshake_offers_total{` + labels + `,alpn="h2",name_class="api",resumed="false",resumption="none",versions="tls13"}`, "values": "0+20x40"},
		{"series": `urnetwork_connect_front_tls_handshake_offers_total{` + labels + `,alpn="h2",name_class="connect",resumed="false",resumption="none",versions="tls13"}`, "values": "0+20x40"},
		// not an api or connect name
		{"series": `urnetwork_connect_front_tls_handshake_offers_total{` + labels + `,alpn="h2",name_class="lb",resumed="false",resumption="none",versions="tls13"}`, "values": "0+100x40"},
		{"series": `urnetwork_front_ech_handshakes_total{` + labels + `,transport="tcp",result="rejected"}`, "values": "0+5x40"},
	}
	accepted := map[string]string{"series": `urnetwork_front_ech_handshakes_total{` + labels + `,transport="tcp",result="accepted"}`, "values": "0+10x40"}
	fixture, err := json.Marshal(map[string]any{
		"evaluation_interval": "1m",
		"tests": []map[string]any{
			{
				"name":         "no ECH handshake accepted yet",
				"interval":     "1m",
				"input_series": handshakes,
				"promql_expr_test": []map[string]any{
					{"expr": expression, "eval_time": "30m", "exp_samples": []map[string]any{{"labels": "{}", "value": 0}}},
				},
			},
			{
				"name":         "ECH handshakes accepted",
				"interval":     "1m",
				"input_series": append(slices.Clone(handshakes), accepted),
				"promql_expr_test": []map[string]any{
					{"expr": expression, "eval_time": "30m", "exp_samples": []map[string]any{{"labels": "{}", "value": 0.25}}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lbalt-ech-share.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("ECH share evaluation: %v\n%s", err, output)
	}
}

// The stat reads every host that runs connect, however many: a fifth edge
// joined while its title and legend still said four.
func TestServicesEdgeCpuNamesNoCountOfEdges(t *testing.T) {
	panel := dashboardPanelById(readTestDashboard(t, "services-overview.json"), servicesEdgeCpuPanel)
	if panel == nil {
		t.Fatal("services overview is missing its services-edge CPU stat")
	}
	count := regexp.MustCompile(`(?i)\b(\d+|two|three|four|five|six|seven|eight) edges\b|\bthe four together\b`)
	texts := []string{panel.Title, panel.Description}
	for _, target := range panel.Targets {
		texts = append(texts, target.LegendFormat)
		if !strings.Contains(target.Expr, `count by (host) (go_goroutines{env="$env",service="connect",instance!=""})`) {
			t.Errorf("services-edge CPU does not find its edges by their connect processes: %s", target.Expr)
		}
	}
	for _, text := range texts {
		if match := count.FindString(text); match != "" {
			t.Errorf("services-edge CPU names a count of edges (%q): %s", match, text)
		}
	}
}

// The log volume reads every selected log line in the range; with every
// service selected that is all of the env's logs. Grafana's step for a 1 h
// range is 2 s, so it counted 1,800 windows per stream (about 47,000 points
// over the 107 service blocks on 12-16) for a chart of a few hundred pixels.
// A minute step keeps the chart and cut the panel from 9.3 s to 6.8 s.
func TestServiceLogsVolumeStepsByAtLeastAMinute(t *testing.T) {
	body, err := dashboardsFs.ReadFile("dashboards/service-logs.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Id       int    `json:"id"`
			Interval string `json:"interval"`
			Targets  []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(body, &dashboard); err != nil {
		t.Fatal(err)
	}
	for _, panel := range dashboard.Panels {
		if panel.Id != serviceLogsVolumePanel {
			continue
		}
		if len(panel.Targets) != 1 || !strings.Contains(panel.Targets[0].Expr, "[$__auto]") {
			t.Fatalf("the log volume does not step by the panel interval: %+v", panel.Targets)
		}
		step, err := time.ParseDuration(panel.Interval)
		if err != nil || step < time.Minute {
			t.Fatalf("the log volume's minimum step = %q, want at least 1m", panel.Interval)
		}
		return
	}
	t.Fatal("service logs is missing its log volume panel")
}

// A panel that reads a metric nothing registers charts no data with no error.
// Every urnetwork_ metric these dashboards read, the template variables
// included, is one the module registers (a histogram's _bucket, _sum and
// _count by its family), or one of the warp grafana fronts' own push metrics,
// which the fronts serve themselves (warp grafana/push_metrics.go).
func TestFrontAndServiceDashboardsReadOnlyRegisteredMetrics(t *testing.T) {
	registered := registeredApplicationMetrics(t)
	isRegistered := func(metric string) bool {
		if slices.Contains(registered, metric) || strings.HasPrefix(metric, "urnetwork_stats_push_") {
			return true
		}
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			if family, ok := strings.CutSuffix(metric, suffix); ok && slices.Contains(registered, family) {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"connect.json", "lbalt.json", "services-overview.json"} {
		dashboard := readTestDashboard(t, name)
		queries := dashboardExpressions(dashboard)
		for _, variable := range dashboard.Templating.List {
			if fields, ok := variable.(map[string]any); ok {
				if query, ok := fields["query"].(string); ok {
					queries = append(queries, query)
				}
			}
		}
		read := 0
		for _, query := range queries {
			for _, metric := range metricNamePattern.FindAllString(query, -1) {
				read += 1
				if !isRegistered(metric) {
					t.Errorf("%s reads %s, which nothing registers: %s", name, metric, query)
				}
			}
		}
		if read == 0 {
			t.Errorf("%s reads no urnetwork metric", name)
		}
	}
}
