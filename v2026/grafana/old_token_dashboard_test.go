// The old token panels of the signals dashboard (session/old_tokens.go): the
// tokens whose client check accepts them, which a gate of auth.yml decides
// about, apart from the others.
package grafana

import (
	"slices"
	"testing"
)

func TestOldTokenPanelsSplitAcceptedFromRefused(t *testing.T) {
	dashboard := readTestDashboard(t, "signals.json")
	for title, wantExpressions := range map[string][]string{
		"old tokens by place and outcome / s": {
			`sum by (condition, kind, place) (rate(urnetwork_auth_old_tokens_total{env="$env",outcome="accepted"}[$__rate_interval]))`,
			`sum by (condition, kind, place, outcome) (rate(urnetwork_auth_old_tokens_total{env="$env",outcome!="accepted"}[$__rate_interval]))`,
		},
		"open connections with an old token": {
			`sum by (condition) (urnetwork_auth_old_token_connections{env="$env"})`,
		},
	} {
		panelIndex := slices.IndexFunc(dashboard.Panels, func(panel testPanel) bool { return panel.Title == title })
		if panelIndex < 0 {
			t.Fatalf("signals dashboard lacks the %q panel", title)
		}
		expressions := []string{}
		for _, target := range dashboard.Panels[panelIndex].Targets {
			expressions = append(expressions, target.Expr)
		}
		if !slices.Equal(expressions, wantExpressions) {
			t.Errorf("%q shows %q, want %q", title, expressions, wantExpressions)
		}
	}
}
