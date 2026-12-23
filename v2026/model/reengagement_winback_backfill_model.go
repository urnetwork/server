package model

// The read behind the one-time win-back backfill
// (controller/reengagement_winback_backfill.go).

import (
	"context"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/reengagement"
)

// NetworkHadWinbackEpisode reports whether stream W ever opened an episode
// for the network or mailed it W1: a reengage.episode.started event of stream
// winback, a w1_winback send, or its re-engagement row on stream winback. Each
// part reads the network's own rows through its network_id index.
func NetworkHadWinbackEpisode(ctx context.Context, networkId server.Id) (had bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					EXISTS (
						SELECT 1 FROM network_onboarding_event
						WHERE network_id = $1 AND name = $2 AND props->>'stream' = $3
					) OR
					EXISTS (
						SELECT 1 FROM network_reengagement_email
						WHERE network_id = $1 AND template = $4
					) OR
					EXISTS (
						SELECT 1 FROM network_reengagement
						WHERE network_id = $1 AND stream = $3
					)
			`,
			networkId,
			EventReengageEpisodeStarted,
			reengagement.StreamWinback,
			reengagement.TemplateW1Winback,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&had))
			}
		})
	})
	return
}
