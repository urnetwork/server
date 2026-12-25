package grafana

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// The routers dashboard reads the counters Main's EdgeRouters push once a
// minute (xops playbook-router-metrics.yml): every family, each query scoped
// to the pushed routers by env and the router variable, rate windows of 5
// minutes so a one-minute push always has samples in them, and no router or
// address named in the document.
func TestRoutersDashboardReadsEveryPushedFamilyScopedByEnvAndRouter(t *testing.T) {
	dashboard := readTestDashboard(t, "routers.json")
	if dashboard.Uid != "urnetwork-routers" {
		t.Errorf("uid = %s, want urnetwork-routers", dashboard.Uid)
	}
	expressions := dashboardExpressions(dashboard)
	queries := strings.Join(expressions, "\n")
	for _, family := range []string{
		"urnetwork_router_cpu_seconds_total",
		"urnetwork_router_softirqs_total",
		"urnetwork_router_softnet_dropped_total",
		"urnetwork_router_softnet_times_squeezed_total",
		"urnetwork_router_network_receive_packets_total",
		"urnetwork_router_network_receive_bytes_total",
		"urnetwork_router_network_transmit_bytes_total",
		"urnetwork_router_network_receive_drop_total",
		"urnetwork_router_network_transmit_drop_total",
		"urnetwork_router_network_receive_errs_total",
		"urnetwork_router_network_transmit_errs_total",
		"urnetwork_router_network_carrier_changes_total",
		"urnetwork_router_nf_conntrack_entries",
		"urnetwork_router_nf_conntrack_entries_limit",
		"urnetwork_router_metrics_heartbeat_timestamp_seconds",
	} {
		if !strings.Contains(queries, family+"{") {
			t.Errorf("no panel reads %s", family)
		}
	}
	selector := regexp.MustCompile(`urnetwork_router_[a-z_]+\{([^}]*)\}`)
	window := regexp.MustCompile(`\[([^\]]+)\]`)
	for _, expression := range expressions {
		for _, match := range selector.FindAllStringSubmatch(expression, -1) {
			if !strings.HasPrefix(match[1], `env="$env",job="router",router=~"$router"`) {
				t.Errorf("selector {%s} is not scoped by env, job router and the router variable: %s", match[1], expression)
			}
		}
		for _, match := range window.FindAllStringSubmatch(expression, -1) {
			if match[1] != "5m" && match[1] != "30m" {
				t.Errorf("range [%s] in %s: a one-minute push needs 5 minutes or more", match[1], expression)
			}
		}
	}
	// a core's busy and softirq are shares of every mode's time, not rates of
	// one mode: a rate divides by the whole window, so a window the push covers
	// in part (a new series, lost pushes) read 0.6-0.75 busy on 15%-busy cores
	allModes := `sum by (router, cpu) (rate(urnetwork_router_cpu_seconds_total{env="$env",job="router",router=~"$router"}[5m]))`
	for _, mode := range []string{"idle", "softirq"} {
		share := fmt.Sprintf(`sum by (router, cpu) (rate(urnetwork_router_cpu_seconds_total{env="$env",job="router",router=~"$router",mode="%s"}[5m])) / %s`, mode, allModes)
		if !strings.Contains(queries, share) {
			t.Errorf("no panel reads a core's %s as a share of every mode's time", mode)
		}
	}
	for _, expression := range expressions {
		if strings.Contains(expression, "urnetwork_router_cpu_seconds_total") && !strings.Contains(expression, allModes) {
			t.Errorf("a core's time read as a rate of one mode, not a share of every mode's: %s", expression)
		}
	}
	body, err := dashboardsFs.ReadFile("dashboards/routers.json")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`by-us-|[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+`).Match(body) {
		t.Error("the dashboard names a router or an address; it reads them from the router variable")
	}
	names := []string{}
	for _, variable := range dashboard.Templating.List {
		name, _ := variable.(map[string]any)["name"].(string)
		names = append(names, name)
	}
	if strings.Join(names, " ") != "env router" {
		t.Errorf("template variables = %v, want env router", names)
	}
}
