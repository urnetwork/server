package grafana

import (
	"context"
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

const embedPartnersFreshSnapshot = "topk(1, (urnetwork_embed_snapshot_timestamp_seconds{env=\"$env\",service=\"taskworker\"} > time() - 1200) and (urnetwork_embed_snapshot_timestamp_seconds{env=\"$env\",service=\"taskworker\"} <= time() + 30))"

// Every Embed partner panel that shows a number reads one fresh snapshot of
// the env's taskworker, so a stopped exporter, or a taskworker that ran an
// older snapshot, shows no data instead of old numbers. The table has a
// column per window and flag, and the document names no partner: names and
// ids come only from the metric labels at runtime.
func TestEmbedPartnersDashboardReadsOneFreshSnapshot(t *testing.T) {
	dashboard := readTestDashboard(t, "embed-partners.json")
	if dashboard.Uid != "urnetwork-embed-partners" || dashboard.Title != "urnetwork / embed partners" {
		t.Fatalf("uid %q title %q", dashboard.Uid, dashboard.Title)
	}
	if slices.Contains(dashboard.Tags, PublicTag) {
		t.Fatal("the Embed partners dashboard names partners and must stay authenticated")
	}
	read := map[string]bool{}
	metricPattern := regexp.MustCompile(`urnetwork_embed_[a-z_]+`)
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, metric := range metricPattern.FindAllString(target.Expr, -1) {
				read[metric] = true
			}
			if !strings.Contains(target.Expr, `env="$env"`) || !strings.Contains(target.Expr, `service="taskworker"`) {
				t.Errorf("panel %q is not scoped to the env's taskworker: %s", panel.Title, target.Expr)
			}
			if panel.Title != "refresh failures in a row" && !strings.Contains(target.Expr, embedPartnersFreshSnapshot) {
				t.Errorf("panel %q does not select one fresh snapshot: %s", panel.Title, target.Expr)
			}
		}
	}
	for _, metric := range []string{
		"urnetwork_embed_snapshot_timestamp_seconds",
		"urnetwork_embed_refresh_failures",
		"urnetwork_embed_partners",
		"urnetwork_embed_active_partners",
		"urnetwork_embed_paying_partners",
		"urnetwork_embed_requests",
		"urnetwork_embed_bytes",
		"urnetwork_embed_bytes_unknown_partners",
		"urnetwork_embed_partner_installations",
		"urnetwork_embed_partner_users",
		"urnetwork_embed_partner_bytes",
		"urnetwork_embed_partner_flags",
	} {
		if !read[metric] {
			t.Errorf("no panel reads %s", metric)
		}
	}

	table := dashboardPanelById(dashboard, 13)
	if table == nil || table.Type != "table" || len(table.Targets) != 12 {
		t.Fatal("missing the per-partner table")
	}
	for i, selector := range []string{
		"urnetwork_embed_partner_installations{",
		`urnetwork_embed_partner_users{env="$env",service="taskworker",window="24h"}`,
		`urnetwork_embed_partner_users{env="$env",service="taskworker",window="7d"}`,
		`urnetwork_embed_partner_users{env="$env",service="taskworker",window="30d"}`,
		`urnetwork_embed_partner_bytes{env="$env",service="taskworker",window="24h"}`,
		`urnetwork_embed_partner_bytes{env="$env",service="taskworker",window="7d"}`,
		`urnetwork_embed_partner_bytes{env="$env",service="taskworker",window="30d"}`,
		`urnetwork_embed_partner_bytes{env="$env",service="taskworker",window="month"}`,
		`urnetwork_embed_partner_bytes{env="$env",service="taskworker",window="previous_month"}`,
		`urnetwork_embed_partner_flags{env="$env",service="taskworker",flag="enabled"}`,
		`urnetwork_embed_partner_flags{env="$env",service="taskworker",flag="paying"}`,
		`urnetwork_embed_partner_flags{env="$env",service="taskworker",flag="pack"}`,
	} {
		target := table.Targets[i]
		if !strings.Contains(target.Expr, selector) || !strings.HasPrefix(target.Expr, "max by (network_id,name,env,service,block,host,instance) (") {
			t.Errorf("table column %d does not read %s per partner: %s", i, selector, target.Expr)
		}
		if !target.Instant {
			t.Errorf("table column %d is not an instant read", i)
		}
	}

	body, err := dashboardsFs.ReadFile("dashboards/embed-partners.json")
	if err != nil {
		t.Fatal(err)
	}
	document := string(body)
	for _, column := range []string{`"users 24h"`, `"users 30d"`, `"data 24h"`, `"data 30d"`, `"data this month"`, `"data last month"`, `"installations"`, `"paying"`, `"pack"`} {
		if !strings.Contains(document, column) {
			t.Errorf("the table lacks the %s column", column)
		}
	}
	uuidPattern := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	if id := uuidPattern.FindString(document); id != "" {
		t.Errorf("the dashboard document holds an id: %s", id)
	}
	var parsed struct {
		Panels []struct {
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, panel := range parsed.Panels {
		for _, target := range panel.Targets {
			if strings.Contains(target.Expr, "network_id=") || strings.Contains(target.Expr, "name=") {
				t.Errorf("a query selects a partner: %s", target.Expr)
			}
		}
	}
}

// Evaluate the actual panel expressions: values of a taskworker that ran an
// older snapshot never mix with the newest snapshot's, a partner the newest
// snapshot no longer has disappears, and an expired or future snapshot shows
// nothing.
func TestEmbedPartnersDashboardPromqlUsesOneFreshSnapshot(t *testing.T) {
	promtool := os.Getenv("URNETWORK_PROMTOOL")
	if promtool == "" {
		var err error
		promtool, err = exec.LookPath("promtool")
		if err != nil {
			t.Fatal("official promtool 3.5.0 is required")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, promtool, "--version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(version), "promtool, version 3.5.0 ") {
		t.Fatal("official promtool 3.5.0 is required")
	}

	dashboard := readTestDashboard(t, "embed-partners.json")
	expression := func(id int, refId string) string {
		panel := dashboardPanelById(dashboard, id)
		if panel == nil {
			t.Fatalf("panel %d is missing", id)
		}
		for _, target := range panel.Targets {
			if target.RefId == refId {
				return strings.ReplaceAll(target.Expr, "$env", "synthetic")
			}
		}
		t.Fatalf("panel %d has no target %s", id, refId)
		return ""
	}
	series := func(metric, instance, labels, value string, count int) map[string]string {
		return map[string]string{
			"series": fmt.Sprintf(`%s{env="synthetic",service="taskworker",host="synthetic-host",block="a",instance=%q%s}`, metric, instance, labels),
			"values": fmt.Sprintf("%sx%d", value, count),
		}
	}
	inputs := func(oldTimestamp string, newTimestamp string, count int) []map[string]string {
		return []map[string]string{
			series("urnetwork_embed_snapshot_timestamp_seconds", "old", "", oldTimestamp, count),
			series("urnetwork_embed_snapshot_timestamp_seconds", "new", "", newTimestamp, count),
			series("urnetwork_embed_partners", "old", `,state="enabled"`, "5", count),
			series("urnetwork_embed_partners", "new", `,state="enabled"`, "2", count),
			series("urnetwork_embed_partner_users", "old", `,network_id="synthetic-1",name="alpha",window="24h"`, "9", count),
			series("urnetwork_embed_partner_users", "old", `,network_id="synthetic-3",name="gamma",window="24h"`, "5", count),
			series("urnetwork_embed_partner_users", "new", `,network_id="synthetic-1",name="alpha",window="24h"`, "3", count),
			series("urnetwork_embed_partner_users", "new", `,network_id="synthetic-2",name="beta",window="24h"`, "7", count),
		}
	}
	partnerLabels := func(networkId string, name string) string {
		return fmt.Sprintf(`{block="a",env="synthetic",host="synthetic-host",instance="new",name=%q,network_id=%q,service="taskworker"}`, name, networkId)
	}
	tableUsers := expression(13, "B")
	totalUsers := expression(9, "A")
	enabledPartners := expression(4, "A")
	topUsers := expression(14, "A")
	tests := []map[string]any{
		{
			"name":         "the newest snapshot replaces the older one",
			"interval":     "1m",
			"input_series": inputs("1180", "1190", 20),
			"promql_expr_test": []map[string]any{
				{"expr": tableUsers, "eval_time": "20m", "exp_samples": []map[string]any{
					{"labels": partnerLabels("synthetic-1", "alpha"), "value": 3},
					{"labels": partnerLabels("synthetic-2", "beta"), "value": 7},
				}},
				{"expr": totalUsers, "eval_time": "20m", "exp_samples": []map[string]any{{"labels": "{}", "value": 10}}},
				{"expr": enabledPartners, "eval_time": "20m", "exp_samples": []map[string]any{{"labels": "{}", "value": 2}}},
				{"expr": topUsers, "eval_time": "20m", "exp_samples": []map[string]any{
					{"labels": `{name="alpha",network_id="synthetic-1"}`, "value": 3},
					{"labels": `{name="beta",network_id="synthetic-2"}`, "value": 7},
				}},
			},
		},
		{
			"name":         "an expired snapshot shows nothing",
			"interval":     "1m",
			"input_series": inputs("1180", "1190", 50),
			"promql_expr_test": []map[string]any{
				{"expr": tableUsers, "eval_time": "45m", "exp_samples": []map[string]any{}},
				{"expr": enabledPartners, "eval_time": "45m", "exp_samples": []map[string]any{}},
			},
		},
		{
			"name":         "a future snapshot shows nothing",
			"interval":     "1m",
			"input_series": inputs("1300", "1300", 20),
			"promql_expr_test": []map[string]any{
				{"expr": tableUsers, "eval_time": "20m", "exp_samples": []map[string]any{}},
				{"expr": totalUsers, "eval_time": "20m", "exp_samples": []map[string]any{}},
			},
		},
	}
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "embed-partners.yml")
	if err := os.WriteFile(path, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("Embed partner expression evaluation: %v\n%s", err, output)
	}
}
