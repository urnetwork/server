// Admission is account state. The gate reader refreshes one set independently
// of requests and drops deleted networks even before their cleanup pass.
package model

import (
	"context"

	"github.com/urnetwork/server"
)

// Install the model read without touching config or the database at startup.
func init() {
	server.RegisterSidecarAdmissions(readSidecarAdmissions)
}

// During dry runs an operator can still admit a review account by hand.
func readSidecarAdmissions(ctx context.Context) map[server.Id]bool {
	config := EarlyAccess().Program(EarlyAccessProgramSidecar)
	if config == nil || !config.Open() {
		return nil
	}
	members := map[server.Id]bool{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
            SELECT a.network_id FROM network_early_access a
            JOIN network n USING (network_id)
            WHERE a.program=$1 AND a.state='admitted'
        `, config.Program)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var networkId server.Id
				server.Raise(rows.Scan(&networkId))
				members[networkId] = true
			}
		})
	})
	return members
}
