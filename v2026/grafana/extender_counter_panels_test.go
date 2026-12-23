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

// The per-extender counters (controller/stats_extender_counters.go) as the
// extenders dashboard reads them. Each closed hour is added by one taskworker,
// so the panels sum over the processes; a series is dropped after its
// extender's last hour and starts again at zero; and the extenders over the
// exporter's cap count as other.

var extenderCounterNames = []string{
	"urnetwork_stats_extender_contracts_total",
	"urnetwork_stats_extender_pings_total",
	"urnetwork_stats_extender_ping_rejections_total",
	"urnetwork_stats_extender_ping_evidence_rejections_total",
	"urnetwork_stats_extender_ping_evidence_pings_total",
}

// The panels that read a per-extender counter sum it over the processes and
// never take a max, which would be one process's part. Those that name
// extenders leave other out, and those that sum over the extenders count it.
func TestExtenderCounterPanelsSumTheProcesses(t *testing.T) {
	dashboard := readTestDashboard(t, "extenders.json")
	selector := regexp.MustCompile(`(urnetwork_stats_extender_[a-z_]+_total)\{([^}]*)\}`)
	readCounters := map[string]bool{}
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, match := range selector.FindAllStringSubmatch(target.Expr, -1) {
				if !slices.Contains(extenderCounterNames, match[1]) {
					continue
				}
				readCounters[match[1]] = true
				namesExtenders := strings.Contains(target.Expr, "by (extender_id)")
				if leavesOtherOut := strings.Contains(match[2], `extender_id!="other"`); leavesOtherOut != namesExtenders {
					t.Errorf("panel %q names extenders: %t, leaves other out: %t: %q", panel.Title, namesExtenders, leavesOtherOut, target.Expr)
				}
				increase := "increase(" + match[0]
				if !strings.Contains(target.Expr, "sum by (extender_id) ("+increase) && !strings.Contains(target.Expr, "sum("+increase) {
					t.Errorf("panel %q does not sum the increase over the processes: %q", panel.Title, target.Expr)
				}
				if regexp.MustCompile(`\b(max|avg|min)\b`).MatchString(target.Expr) {
					t.Errorf("panel %q reads one process's part: %q", panel.Title, target.Expr)
				}
			}
		}
	}
	for _, name := range extenderCounterNames {
		if !readCounters[name] {
			t.Errorf("no panel reads %s", name)
		}
	}
}

// Every panel of a per-extender counter, evaluated by promtool two hours into
// the histories below, reads what the hours counted, to the whole number: one
// extender whose hours two processes counted, one whose series was dropped and
// started again at zero, one counted in a single hour, and other, which the
// rankings leave out and the sums count. (increase() extrapolates a dropped
// series by half a sample interval: a minute's here, 15 seconds' in the store.)
func TestExtenderCounterPanelsReadWhatTheHoursCount(t *testing.T) {
	promtool := os.Getenv("URNETWORK_PROMTOOL")
	if promtool == "" {
		var err error
		promtool, err = exec.LookPath("promtool")
		if err != nil {
			t.Fatal("official promtool 3.5.0 is required; run bash ./grafana/promtool.sh from the server root and export its path as URNETWORK_PROMTOOL")
		}
	}
	dashboard := readTestDashboard(t, "extenders.json")

	// a sample a minute, read at 2 hours. Every history starts at its zero, as
	// the exporter starts a series.
	type history struct {
		instance, extenderId, pingerKind, values string
		// what its hours count
		count float64
	}
	histories := []history{
		// two hours, each added by another process
		{"i1", "x", "extender", "0x10 30x110", 30},
		{"i2", "x", "extender", "_x60 0x2 12x60", 12},
		{"i2", "x", "provider", "_x60 0x2 5x60", 5},
		// dropped after its hour, and started again at zero
		{"i1", "y", "extender", "0x5 57x10 _x30 0x2 12x80", 69},
		// one hour, ever
		{"i1", "z", "provider", "0x10 7x30 _x90", 7},
		{"i1", "other", "extender", "0x10 100x110", 100},
	}
	variables := strings.NewReplacer(`$env`, "synthetic", `$__range`, "2h", "[1h]", "[2h]")

	tests := []map[string]any{}
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			counter := ""
			for _, name := range extenderCounterNames {
				if strings.Contains(target.Expr, name+"{") {
					counter = name
				}
			}
			if counter == "" {
				continue
			}
			inputSeries := []map[string]string{}
			for _, name := range extenderCounterNames {
				for _, h := range histories {
					labels := fmt.Sprintf(`env="synthetic",service="taskworker",block="g1",host="h1",instance=%q,extender_id=%q`, h.instance, h.extenderId)
					if name == "urnetwork_stats_extender_pings_total" {
						labels += fmt.Sprintf(`,pinger_kind=%q`, h.pingerKind)
					} else {
						// the other counters have one series for both kinds
						if h.pingerKind == "provider" && h.extenderId == "x" {
							continue
						}
					}
					inputSeries = append(inputSeries, map[string]string{
						"series": name + "{" + labels + "}",
						"values": h.values,
					})
				}
			}
			expected := []map[string]any{}
			isRatio := strings.Contains(target.Expr, "/")
			// per extender, or over all of them
			if strings.Contains(target.Expr, "by (extender_id)") {
				extenderIdCounts := map[string]float64{}
				for _, h := range histories {
					if h.extenderId == "other" || (h.pingerKind == "provider" && h.extenderId == "x" && counter != "urnetwork_stats_extender_pings_total") {
						continue
					}
					extenderIdCounts[h.extenderId] += h.count
				}
				for _, extenderId := range []string{"x", "y", "z"} {
					value := extenderIdCounts[extenderId]
					if isRatio {
						// the refusals and the pings have the same histories here
						if value < 10 {
							continue
						}
						value = 1
					}
					expected = append(expected, map[string]any{"labels": fmt.Sprintf(`{extender_id=%q}`, extenderId), "value": value})
				}
			} else {
				var total float64
				for _, h := range histories {
					if strings.Contains(target.Expr, "pinger_kind=") {
						if strings.Contains(target.Expr, fmt.Sprintf(`pinger_kind="%s"`, h.pingerKind)) {
							total += h.count
						}
						continue
					}
					if h.pingerKind == "provider" && h.extenderId == "x" {
						continue
					}
					total += h.count
				}
				expected = append(expected, map[string]any{"labels": "{}", "value": total})
			}
			tests = append(tests, map[string]any{
				"name":         fmt.Sprintf("%s %s", panel.Title, target.RefId),
				"interval":     "1m",
				"input_series": inputSeries,
				"promql_expr_test": []map[string]any{{
					"expr":        "round(" + variables.Replace(target.Expr) + ")",
					"eval_time":   "120m",
					"exp_samples": expected,
				}},
			})
		}
	}
	if len(tests) != 9 {
		t.Fatalf("%d queries read the per-extender counters, want 9", len(tests))
	}
	fixture, err := json.Marshal(map[string]any{"evaluation_interval": "1m", "tests": tests})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "extender-counters.yml")
	if err := os.WriteFile(path, fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if output, err := exec.CommandContext(ctx, promtool, "test", "rules", path).CombinedOutput(); err != nil {
		t.Fatalf("per-extender panels: %v\n%s", err, output)
	}
}
