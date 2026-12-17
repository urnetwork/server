package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// The hosted store's side of entry 23's storage charge (DESIGN-SECOND-PASS.md §48.11, D-TIER-25, Q-TIER-22, Q-TIER-23;
// §9.6's kind 7 row and §9.9's suspension, entry 23's items 16 and 21; tier-storage-charge):
//
//	sample     each hour sidecar/work's compute_storage charges every network NetworkStorageChargeSample names, at its
//	           logical stored bytes: network_quota_state's count (§20.7), evs's nightly count moved by its usage
//	           batches' deltas, the search index's objects among them, from which a deletion a preservation hold
//	           stops has left at its move to held (owner decision 184)
//	suspended  a network whose hosted storage is on credits, holds bytes, and whose compute account is suspended
//	           (§9.9) has its hosted store read-only: GetQuotaOverLimit names it in the storage map whatever
//	           enforce_sidecar_limits says, since an unpaid balance is no plan limit that ships dark, so evs refuses
//	           payload-adding uploads and pushes and passes reads, exports, deletes, erasures, maintenance pushes and the
//	           migration wizard's reads and frees (evsservice/quota_gate.go); a top-up that lifts the account out of
//	           suspension takes it off the list at the next reread, and nothing is deleted by it
//
// Who is on credits: a network whose compute tier has not ended (compute_tier, states active, in retry and ending at
// its period's end), whose plan includes no hosted storage (§48.11's "Who stores where"). tier-storage-plan-rules
// widens it with Team, whose pooled storage gives way to the charge, and with the hosted copies kept after a fall
// from a paid plan and any hosted bytes a Community or Pro network keeps on credits (Q-TIER-36), each read here.
// Until then Pro's 100 GiB, Team's pool and a downgrade's grace stay as they are, uncharged.
//
// Both reads need MG2's network_quota_state and MG-C1's compute tables: a binary that links either not reads nothing
// here.

// Refused: this binary does not link the tables the storage charge reads.
var ErrNetworkStorageChargeUnavailable = errors.New("network storage charge: this binary does not link network_quota_state and the compute ledger")

// The compute tier states whose network's hosted storage is on credits: every state but ended.
var networkStorageChargeTierStates = []int16{
	int16(sidecarmodel.ComputeTierStateActive),
	int16(sidecarmodel.ComputeTierStateRetry),
	int16(sidecarmodel.ComputeTierStateEnding),
}

// The predicate, over network_quota_state AS state, of a network whose hosted storage is on credits, its tier
// states the statement's argument numbered tierStatesArg.
func networkStorageOnCreditsSql(tierStatesArg int) string {
	return fmt.Sprintf(`EXISTS (
		SELECT 1
		FROM compute_tier tier
		WHERE tier.network_id = state.network_id AND tier.state = ANY($%d::smallint[])
	)`, tierStatesArg)
}

func networkStorageChargeLinked() bool {
	return server.SidecarMg2Linked() && server.SidecarMgC1Linked()
}

// One network's place in the hosted store's hourly sample.
type NetworkStorageChargeSample struct {
	NetworkId server.Id
	// The network's logical stored bytes, §20.7's count.
	StoredByteCount int64
}

// Up to limit networks whose hosted storage is on credits and holds bytes, in network order after after (nil: from
// the first), each with its stored count: sidecar/work's compute_storage's sample (§48.11). One statement a page, on
// network_quota_state's primary key.
func NetworkStorageChargeSampleNetworks(ctx context.Context, after *server.Id, limit int) (samples []*NetworkStorageChargeSample, returnErr error) {
	if !networkStorageChargeLinked() {
		return nil, ErrNetworkStorageChargeUnavailable
	}
	if limit <= 0 {
		return nil, fmt.Errorf("a page of %d networks", limit)
	}
	samples = []*NetworkStorageChargeSample{}
	server.Db(ctx, func(conn server.PgConn) {
		args := []any{limit, networkStorageChargeTierStates}
		cursor := ``
		if after != nil {
			args = append(args, *after)
			cursor = ` AND state.network_id > $3`
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT state.network_id, state.stored_byte_count
				FROM network_quota_state state
				WHERE state.stored_byte_count > 0 AND `+networkStorageOnCreditsSql(2)+cursor+`
				ORDER BY state.network_id
				LIMIT $1
			`,
			args...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				sample := &NetworkStorageChargeSample{}
				server.Raise(result.Scan(&sample.NetworkId, &sample.StoredByteCount))
				samples = append(samples, sample)
			}
		})
	})
	return
}

// The refusal a suspended network's hosted store answers payload with (§48.11's "When the balance runs out"): at the
// limit, its stored count both limit and used, a payment lifting it, the shape a grace's default refusal has, so a
// device reads it as storage it can pay to write to again.
func networkStorageSuspendedRefusal(storedByteCount int64) *sidecar.QuotaRefusal {
	return &sidecar.QuotaRefusal{
		LimitKey: quotaStorageLimitKey,
		Limit:    storedByteCount,
		Used:     storedByteCount,
		Upgrade:  true,
	}
}

// The networks whose hosted storage is on credits, holds bytes and whose compute account is suspended, each with its
// refusal, paged by network as GetQuotaOverLimit pages its own read; nil where this binary does not link the tables,
// so a binary without the compute ledger refuses nothing for it.
func getQuotaStorageSuspended(ctx context.Context) map[server.Id]*sidecar.QuotaRefusal {
	if !networkStorageChargeLinked() {
		return nil
	}
	settings := networkQuotaStateSettings
	refusals := map[server.Id]*sidecar.QuotaRefusal{}
	var after *server.Id
	for {
		type suspendedRow struct {
			networkId       server.Id
			storedByteCount int64
		}
		page := []*suspendedRow{}
		server.Db(ctx, func(conn server.PgConn) {
			args := []any{settings.OverLimitPageSize, networkStorageChargeTierStates, int16(sidecarmodel.ComputeAccountStateSuspended)}
			cursor := ``
			if after != nil {
				args = append(args, *after)
				cursor = ` AND state.network_id > $4`
			}
			result, err := conn.Query(
				ctx,
				`
					SELECT state.network_id, state.stored_byte_count
					FROM network_quota_state state
					JOIN compute_account account ON account.network_id = state.network_id
					WHERE
						state.stored_byte_count > 0 AND
						account.state = $3 AND
						`+networkStorageOnCreditsSql(2)+cursor+`
					ORDER BY state.network_id
					LIMIT $1
				`,
				args...,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					row := &suspendedRow{}
					server.Raise(result.Scan(&row.networkId, &row.storedByteCount))
					page = append(page, row)
				}
			})
		})
		for _, row := range page {
			refusals[row.networkId] = networkStorageSuspendedRefusal(row.storedByteCount)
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

// Adds the suspended networks' refusals to overLimit's storage map, keeping a refusal already there.
func addQuotaStorageSuspended(overLimit *sidecar.QuotaOverLimit, suspended map[server.Id]*sidecar.QuotaRefusal) {
	for networkId, refusal := range suspended {
		if _, ok := overLimit.StorageNetworkIdRefusals[connect.Id(networkId)]; !ok {
			overLimit.StorageNetworkIdRefusals[connect.Id(networkId)] = refusal
		}
	}
}
