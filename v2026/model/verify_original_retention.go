package model

// The retention of the verify trails and the original transitions (server
// verify_retention_schema.go; owner decision, 2026-12-12: "30 days"): kept 30
// days, and deleted after that by RemoveExpiredVerifyOriginals alone, the one
// writer whose transaction the guards admit a delete in.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How long the verify trails, the original transitions and the request index
// rows that name them are kept. The guards admit a delete only of a row older
// than the same 30 days, which verifyOriginalRetentionCutoffSql reads as they
// do.
const VerifyOriginalRetention = 30 * 24 * time.Hour

// The time before which a row is past its retention, by the database's
// clock, as the guards read it. Within one transaction it is one time.
const verifyOriginalRetentionCutoffSql = `((now() AT TIME ZONE 'utc') - interval '30 days')`

// What one run of the retention deleted.
type VerifyOriginalRetentionResult struct {
	Requests    int64
	Lookups     int64
	Transitions int64
	Trails      int64
}

// RemoveExpiredVerifyOriginals deletes, in one transaction that sets
// urnetwork.verify_retention, at most limit of the oldest transitions observed
// past the retention, with the request index rows that name them first, as
// they reference them (requests, then lookups, then the transitions), and at
// most limit of the oldest trails created past it. The batch of transitions is
// read before any delete, by the clock the guards read.
func RemoveExpiredVerifyOriginals(ctx context.Context, limit int) (result VerifyOriginalRetentionResult) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		result = VerifyOriginalRetentionResult{}
		server.RaisePgResult(tx.Exec(ctx, `SET LOCAL urnetwork.verify_retention = 'on'`))

		trailIds := []server.Id{}
		previousDepths := []int32{}
		rows, err := tx.Query(
			ctx,
			`
				SELECT trail_id, previous_depth
				FROM verify_original_transition
				WHERE observed_time < `+verifyOriginalRetentionCutoffSql+`
				ORDER BY observed_time, trail_id, previous_depth
				LIMIT $1
			`,
			limit,
		)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var trailId server.Id
				var previousDepth int32
				server.Raise(rows.Scan(&trailId, &previousDepth))
				trailIds = append(trailIds, trailId)
				previousDepths = append(previousDepths, previousDepth)
			}
		})
		if 0 < len(trailIds) {
			for _, table := range []struct {
				name  string
				count *int64
			}{
				{name: "verify_original_request", count: &result.Requests},
				{name: "verify_original_request_lookup", count: &result.Lookups},
				{name: "verify_original_transition", count: &result.Transitions},
			} {
				tag := server.RaisePgResult(tx.Exec(
					ctx,
					`
						DELETE FROM `+table.name+`
						USING unnest($1::uuid[], $2::int[]) AS expired (trail_id, previous_depth)
						WHERE
							`+table.name+`.trail_id = expired.trail_id AND
							`+table.name+`.previous_depth = expired.previous_depth
					`,
					trailIds,
					previousDepths,
				))
				*table.count = tag.RowsAffected()
			}
		}

		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM verify_trail
				WHERE trail_id IN (
					SELECT trail_id
					FROM verify_trail
					WHERE create_time < `+verifyOriginalRetentionCutoffSql+`
					ORDER BY create_time, trail_id
					LIMIT $1
				)
			`,
			limit,
		))
		result.Trails = tag.RowsAffected()
	})
	return
}
