// SPDX-License-Identifier: MPL-2.0

package model

import (
	"context"

	"github.com/urnetwork/server"
)

// HasOnboardingEventForSurface reports whether the network has an event of
// the name whose surface prop is surface: the once per network and surface
// rule of the welcome offer decision (EventOfferScreenEligible). The
// network's rows are read through network_onboarding_event_network_id_at, a
// few per network.
func HasOnboardingEventForSurface(ctx context.Context, networkId server.Id, name string, surface string) (exists bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT 1
				FROM network_onboarding_event
				WHERE network_id = $1 AND name = $2 AND props->>'surface' = $3
				LIMIT 1
			`,
			networkId,
			name,
			surface,
		)
		server.WithPgResult(result, err, func() {
			exists = result.Next()
		})
	})
	return
}
