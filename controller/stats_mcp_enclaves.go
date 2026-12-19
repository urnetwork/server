package controller

import (
	"context"

	"github.com/urnetwork/server/model"
)

// The public count of MCP enclaves ever created (sidecar DESIGN-MCP.md §51.27; UI-95, Q-AG-27, D-AG-35), one number
// across every network, which the warp grafana front's /stats.json carries as mcp_enclaves_created and ur.io's home
// band shows beside the networks once the MCP enclave's gate opens:
//
//	urnetwork_stats_mcp_enclaves_created             MCP enclaves ever created (db, compute_mcp_enclave_count)
//
// A binary that does not link MG-C3 never sets it, so the gauge is never exported and the feed has no field, which the
// band reads as no count rather than a zero. grafana/dashboards/mcp.json shows it.
var statsMcpEnclavesCreatedGauge = newStatsGauge(
	"mcp_enclaves_created",
	"MCP enclaves ever created, across all networks",
)

// Sets the gauge from the durable count where the binary links its table.
func statsRefreshMcpEnclaves(ctx context.Context) {
	if count, ok := model.CountMcpEnclavesCreated(ctx); ok {
		statsMcpEnclavesCreatedGauge.set(float64(count))
	}
}
