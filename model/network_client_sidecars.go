// Display bindings on the devices already selected for a page. The app
// alone knows whether this device has paired with any of these sidecars.
package model

import (
	"context"

	"github.com/urnetwork/server"
)

// Read once in the list's transaction. Match direct bindings and direct
// children. A newer generation on another device supersedes an old binding
// even if that device is outside this page or no longer active.
func readDeviceSidecarsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, listedClientIds []server.Id, clientIdInfos map[server.Id]*NetworkClientInfo) {
	// Start at the network's indexed identities, then each identity's
	// newest binding. A client window's source_client_id has no index.
	rows, err := tx.Query(ctx, `
		SELECT COALESCE(bound.source_client_id, bound.client_id), identity_row.sidecar_id
		FROM sidecar_identity identity_row
		CROSS JOIN LATERAL (
			SELECT binding.client_id
			FROM sidecar_identity_binding binding
			WHERE binding.sidecar_id = identity_row.sidecar_id
			ORDER BY binding.generation DESC
			LIMIT 1
		) current_binding
		JOIN network_client bound ON bound.client_id = current_binding.client_id
		WHERE
			identity_row.network_id = $1 AND identity_row.status = $3 AND
			bound.network_id = $1 AND bound.active AND
			COALESCE(bound.source_client_id, bound.client_id) = ANY($2::uuid[])
		ORDER BY identity_row.sidecar_id
	`, networkId, listedClientIds, SidecarIdentityStatusActive)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var clientId, sidecarId server.Id
			server.Raise(rows.Scan(&clientId, &sidecarId))
			if device := clientIdInfos[clientId]; device != nil {
				device.SidecarIds = append(device.SidecarIds, sidecarId)
			}
		}
	})
}
