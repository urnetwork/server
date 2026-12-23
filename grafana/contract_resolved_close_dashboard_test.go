package grafana

import (
	"testing"
)

// The counter's purpose is to tell the other side's normal close from a client
// that keeps reporting a contract that is over, so its panel must keep the
// sender and the age apart, for every service that takes close reports.
func TestResolvedContractClosesPanelShowsSenderAndAge(t *testing.T) {
	const closes = `(rate(urnetwork_connect_resolved_contract_closes_total{env="$env",instance!=""}[$__rate_interval]))`
	assertDiagnosticDashboardPanels(t, "connect.json", []diagnosticDashboardPanel{
		{id: 170, unit: "ops", targets: []testTarget{
			{Expr: "sum by (service, party, age) " + closes, LegendFormat: "{{service}} {{party}} {{age}}"},
			{Expr: "sum by (ingress, report, kind) " + closes, LegendFormat: "report {{ingress}} {{report}} {{kind}}"},
		}, descriptionParts: []string{"contract_already_closed", "crossed the settlement", "keeps reporting", "no recorded close time", "starts at zero"}},
	})
}
