// Keeps the connect dashboard's split of exchange traffic by where its peer
// runs: in process (the same block), over a socket to the same host, and over
// a socket to another host, which crosses the LAN switch.
package grafana

import "testing"

// Each byte counts once: the in-process links as sent, and the sockets both
// ways at their dialing end, the only end that knows the peer's host. The
// accepting end's copies, peer=accepted, stay out.
func TestConnectDashboardSplitsExchangeTrafficByPeer(t *testing.T) {
	const selector = `env="$env",block=~"$block",host=~"$host",instance!=""`
	assertDiagnosticDashboardPanels(t, "connect.json", []diagnosticDashboardPanel{
		{
			id: 123, unit: "bps",
			targets: []testTarget{
				{
					Expr:         `sum by (op) (rate(urnetwork_connect_exchange_local_bytes_total{` + selector + `,direction="sent",kind="data"}[$__rate_interval])) * 8`,
					LegendFormat: "same process {{op}}",
				},
				{
					Expr:         `sum by (peer, op) (rate(urnetwork_connect_exchange_io_bytes_total{` + selector + `,kind="data",peer=~"same_host|other_host"}[$__rate_interval])) * 8`,
					LegendFormat: "{{peer}} {{op}}",
				},
			},
			descriptionParts: []string{"in-memory delivery", "dialing end", "stays off the LAN switch", "crosses it", "peer=accepted", "nothing counts twice", "before the peer label"},
		},
	})
}
