package grafana

import (
	"slices"
	"strings"
	"testing"
)

// The providers dashboard's post-quantum identity row (connect
// PQ-IDENTITY.md §3.6): the seal-proven providers by whether a post-quantum
// identity key is listed for them, the listed share that starts strict
// post-quantum identity at 80% (owner decision D8), and whether it started.

var providersPostQuantumIdentityMetrics = []string{
	"urnetwork_stats_post_quantum_identity_providers",
	"urnetwork_stats_post_quantum_identity_share",
	"urnetwork_stats_post_quantum_identity_strict",
}

// Each gauge is read replica-safely with max and scoped to the env, every
// panel reading them explains itself with the design and sits below the row,
// and none of it is public.
func TestProvidersDashboardShowsThePostQuantumIdentityShare(t *testing.T) {
	dashboard := readTestDashboard(t, "providers.json")
	expressions := dashboardExpressions(dashboard)
	joined := strings.Join(expressions, "\n")

	for question, read := range map[string]string{
		"seal-proven providers by listing": `max by (state) (urnetwork_stats_post_quantum_identity_providers{env="$env"})`,
		"the listed share":                 `max(urnetwork_stats_post_quantum_identity_share{env="$env"})`,
		"strict started":                   `max(urnetwork_stats_post_quantum_identity_strict{env="$env"})`,
	} {
		if !strings.Contains(joined, read) {
			t.Errorf("no panel answers %q (expected a read of %s)", question, read)
		}
	}
	for _, expression := range expressions {
		for _, metric := range providersPostQuantumIdentityMetrics {
			assertReplicaSafeReads(t, "post-quantum identity row", expression, metric, `{env="$env"`)
		}
	}

	rowY := -1
	for _, panel := range dashboard.Panels {
		if panel.Type == "row" && strings.Contains(panel.Title, "PQ-IDENTITY.md") {
			rowY = panel.GridPos.Y
		}
	}
	if rowY < 0 {
		t.Fatal("no post-quantum identity row")
	}
	panels := 0
	for _, panel := range dashboard.Panels {
		reads := false
		for _, target := range panel.Targets {
			for _, metric := range providersPostQuantumIdentityMetrics {
				if strings.Contains(target.Expr, metric) {
					reads = true
				}
			}
		}
		if !reads {
			continue
		}
		panels += 1
		if !strings.Contains(panel.Description, "PQ-IDENTITY.md") {
			t.Errorf("panel %q does not explain itself with the design", panel.Title)
		}
		if panel.GridPos.Y <= rowY {
			t.Errorf("panel %q sits above the post-quantum identity row", panel.Title)
		}
	}
	if panels != 2 {
		t.Errorf("%d panels read the row's metrics, want 2", panels)
	}

	for _, metric := range providersPostQuantumIdentityMetrics {
		if slices.Contains(publicSafeMetrics, metric) {
			t.Errorf("%s is internal and must not be public-safe", metric)
		}
		for _, entry := range mustReadDashboardDir(t) {
			other := readTestDashboard(t, entry)
			if !slices.Contains(other.Tags, PublicTag) {
				continue
			}
			if strings.Contains(strings.Join(dashboardExpressions(other), "\n"), metric) {
				t.Errorf("public dashboard %s reads the internal %s", entry, metric)
			}
		}
	}
}
