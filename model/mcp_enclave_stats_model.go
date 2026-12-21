package model

import (
	"context"

	"github.com/urnetwork/server"
)

// The count of MCP enclaves ever created (sidecar DESIGN-MCP.md §51.27; D-AG-35): compute_mcp_enclave_count's one
// number, which the compute block's MCP enclave broker steps in the transaction that claims each network's MCP enclave
// and never lowers. Nothing about any network is read. ok is false in a binary that does not link MG-C3, where the
// table lives, so the stats feed then carries no field.
func CountMcpEnclavesCreated(ctx context.Context) (count int64, ok bool) {
	if !server.SidecarMgC3Linked() {
		return 0, false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT created_count FROM compute_mcp_enclave_count WHERE count_id = 1`)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&count))
			}
		})
	})
	return count, true
}
