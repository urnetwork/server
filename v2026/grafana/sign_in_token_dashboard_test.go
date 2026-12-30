// The sign-in token key panels of the signals dashboard (PQ plan G3,
// session/TOKEN-HS512.md): who each key verifies for, by algorithm and kid,
// and the classical tokens whose apps have not swapped them for HS512, by app,
// which the owner counts before setting the classical stop date. And the tokens
// that revoked keys signed (session/by_jwt_revoked_key.go), and the keys behind
// validator classes and mailed links (session/derived_key.go).
package grafana

import (
	"slices"
	"testing"
)

func TestSignInTokenKeyPanelsCountByKidAndByApp(t *testing.T) {
	dashboard := readTestDashboard(t, "signals.json")
	for title, wantExpressions := range map[string][]string{
		"jwt verifications by algorithm and kid / s": {
			`sum by (algorithm, key, kid) (rate(urnetwork_auth_jwt_key_verifications_total{env="$env"}[$__rate_interval]))`,
		},
		"classical tokens not swapped for HS512, by app / s": {
			`sum by (algorithm, age, version, platform) (rate(urnetwork_auth_jwt_app_verifications_total{env="$env",algorithm!="HS512",age!="fresh"}[$__rate_interval]))`,
			`sum by (algorithm) (rate(urnetwork_auth_jwt_app_verifications_total{env="$env"}[$__rate_interval]))`,
		},
	} {
		var panel *testPanel
		for panelIndex := range dashboard.Panels {
			if dashboard.Panels[panelIndex].Title == title {
				panel = &dashboard.Panels[panelIndex]
				break
			}
		}
		if panel == nil {
			t.Fatalf("signals dashboard lacks the %q panel", title)
		}
		expressions := []string{}
		for _, target := range panel.Targets {
			expressions = append(expressions, target.Expr)
		}
		for _, want := range wantExpressions {
			if !slices.Contains(expressions, want) {
				t.Errorf("%q lacks %q", title, want)
			}
		}
		if panel.FieldConfig.Defaults.Unit != "ops" {
			t.Errorf("%q has unit %q, want ops", title, panel.FieldConfig.Defaults.Unit)
		}
	}
}

// The panel shows the count the alert RevokedKeyTokens reads, by service, and
// the checks beside it: while some are limited, an empty first query doesn't
// mean that no revoked key signed a token.
func TestRevokedKeyPanelShowsRefusalsAndChecks(t *testing.T) {
	const title = "tokens signed with a revoked key, last 10 minutes"
	dashboard := readTestDashboard(t, "signals.json")
	for _, panel := range dashboard.Panels {
		if panel.Title != title {
			continue
		}
		expressions := []string{}
		for _, target := range panel.Targets {
			expressions = append(expressions, target.Expr)
		}
		for _, want := range []string{
			`sum by (service) (increase(urnetwork_auth_jwt_rejections_total{env="$env",cause="revoked_key"}[10m]))`,
			`sum by (result) (increase(urnetwork_auth_jwt_revoked_key_checks_total{env="$env"}[10m]))`,
		} {
			if !slices.Contains(expressions, want) {
				t.Errorf("%q lacks %q", title, want)
			}
		}
		return
	}
	t.Fatalf("signals dashboard lacks the %q panel", title)
}

// The panel shows the checks the alert DerivedTokenKeyNotAllowed reads, for
// every purpose and key, and names by kid the keys that sign no longer or never.
func TestDerivedTokenPanelNamesTheKeys(t *testing.T) {
	const title = "validator classes and mailed links checked, by the key that signed, last 10 minutes"
	dashboard := readTestDashboard(t, "signals.json")
	for _, panel := range dashboard.Panels {
		if panel.Title != title {
			continue
		}
		expressions := []string{}
		for _, target := range panel.Targets {
			expressions = append(expressions, target.Expr)
		}
		for _, want := range []string{
			`sum by (purpose, key) (increase(urnetwork_auth_derived_token_checks_total{env="$env"}[10m]))`,
			`sum by (purpose, key, kid) (increase(urnetwork_auth_derived_token_key_checks_total{env="$env",key!="signing"}[10m]))`,
		} {
			if !slices.Contains(expressions, want) {
				t.Errorf("%q lacks %q", title, want)
			}
		}
		return
	}
	t.Fatalf("signals dashboard lacks the %q panel", title)
}
