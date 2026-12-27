package model

// The sidecar of the app a request comes from (DESIGN-COMPUTE §48.6): a store purchase's report carries the app's own
// client token, whose device runs its sidecar under a child of that client (DESIGN 5.8), so a plan the App Store or
// Play sold can say which device changes it. Read from rows api holds for §7.4's admission (§2.8's api-6).

import (
	"context"

	"github.com/urnetwork/server"
)

// networkId's active sidecar whose client is clientId or a child of it, the newest binding's where the app was
// enrolled again; nil where the app runs none, and in a binary without MG1. Read from the network's identities, since
// network_client has no index on source_client_id.
func GetAppSidecarId(ctx context.Context, networkId server.Id, clientId server.Id) *server.Id {
	if !server.SidecarMg1Linked() {
		return nil
	}
	var sidecarId *server.Id
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT sidecar_identity.sidecar_id
				FROM sidecar_identity
				INNER JOIN sidecar_identity_binding ON
					sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
				INNER JOIN network_client ON
					network_client.client_id = sidecar_identity_binding.client_id AND
					network_client.network_id = sidecar_identity.network_id
				WHERE
					sidecar_identity.network_id = $1 AND
					sidecar_identity.status = $2 AND
					(network_client.client_id = $3 OR network_client.source_client_id = $3)
				ORDER BY sidecar_identity_binding.create_time DESC, sidecar_identity_binding.generation DESC, sidecar_identity.sidecar_id
				LIMIT 1
			`,
			networkId,
			SidecarIdentityStatusActive,
			clientId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				sidecarId = &id
			}
		})
	})
	return sidecarId
}
