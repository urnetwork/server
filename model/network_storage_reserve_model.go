package model

import (
	"context"

	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The hosted store's side of entry 23's retention reserve (DESIGN-SECOND-PASS.md §48.11's "The retention reserve",
// D-TIER-31; DESIGN §20.7's storage row as the entry amends it; tier-storage-retention-reserve): each hour sidecar's
// compute_settle recomputes a network's storage reserve, compute_reserve's kind 2, with its storage charge, and where
// the balance can't fund the reserve's growth the reserve keeps what it has, its target above it. GetQuotaOverLimit
// names every such network in the storage map, whatever enforce_sidecar_limits says, since an unfunded reserve is the
// compute balance's answer and no plan limit that ships dark: evs refuses payload-adding uploads and pushes and passes
// reads, downloads, exports, deletes, erasures, maintenance pushes and the migration wizard's reads and frees
// (evsservice/quota_gate.go), and nothing is deleted. A top-up that funds the target at the next hour's recompute
// takes it off the list at the reread after.
//
// The refusal names the compute balance (QuotaLimitKeyComputeBalance): its limit the reserve's target and its used
// what the reserve holds, in nano-USD, a purchase lifting it, so evs answers 402 QUOTA_PAYMENT and a device reads it
// as the compute balance's insufficient_quota, which opens the upsell sheet (§48.15; question
// tier-storage-retention-reserve-refusal-limit-key).
//
// The read needs MG-C1's compute_reserve: a binary that does not link it refuses nothing for it.

// The limit_key of a refusal the compute balance answers: an unfunded storage retention reserve's.
const QuotaLimitKeyComputeBalance = "compute_balance"

// The refusal of a network whose storage reserve holds amountNanoUsd of a target of targetNanoUsd.
func networkStorageReserveRefusal(targetNanoUsd int64, amountNanoUsd int64) *sidecar.QuotaRefusal {
	return &sidecar.QuotaRefusal{
		LimitKey: QuotaLimitKeyComputeBalance,
		Limit:    targetNanoUsd,
		Used:     amountNanoUsd,
		Upgrade:  true,
	}
}

// The networks whose storage reserve the balance did not fund at its last recompute, each with its refusal, paged by
// network as GetQuotaOverLimit pages its own read; nil where this binary does not link compute_reserve.
func getQuotaStorageReserveUnfunded(ctx context.Context) map[server.Id]*sidecar.QuotaRefusal {
	if !server.SidecarMgC1Linked() {
		return nil
	}
	settings := networkQuotaStateSettings
	refusals := map[server.Id]*sidecar.QuotaRefusal{}
	var after *server.Id
	for {
		type unfundedRow struct {
			networkId     server.Id
			amountNanoUsd int64
			targetNanoUsd int64
		}
		page := []*unfundedRow{}
		server.Db(ctx, func(conn server.PgConn) {
			args := []any{settings.OverLimitPageSize, int16(sidecarmodel.ComputeReserveKindStorageRetention)}
			cursor := ``
			if after != nil {
				args = append(args, *after)
				cursor = ` AND network_id > $3`
			}
			result, err := conn.Query(
				ctx,
				`
					SELECT network_id, amount_nano_usd, target_nano_usd
					FROM compute_reserve
					WHERE
						kind = $2 AND
						end_time IS NULL AND
						target_nano_usd IS NOT NULL AND
						amount_nano_usd < target_nano_usd`+cursor+`
					ORDER BY network_id
					LIMIT $1
				`,
				args...,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					row := &unfundedRow{}
					server.Raise(result.Scan(&row.networkId, &row.amountNanoUsd, &row.targetNanoUsd))
					page = append(page, row)
				}
			})
		})
		for _, row := range page {
			refusals[row.networkId] = networkStorageReserveRefusal(row.targetNanoUsd, row.amountNanoUsd)
		}
		if len(page) < settings.OverLimitPageSize {
			return refusals
		}
		if settings.OverLimitMaxNetworkCount <= len(refusals) {
			quotaOverLimitTruncatedCounter.Inc()
			return refusals
		}
		last := page[len(page)-1].networkId
		after = &last
	}
}
