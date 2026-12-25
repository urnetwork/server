package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The hosted store's side of entry 23's storage charge (DESIGN-SECOND-PASS.md §48.11, D-TIER-25, Q-TIER-22, Q-TIER-23;
// §9.6's kind 7 row and §9.9's suspension, entry 23's items 16 and 21; tier-storage-charge):
//
//	sample     each hour sidecar/work's compute_storage charges every network NetworkStorageChargeSample names, at its
//	           logical stored bytes above what its plan includes (network_storage_included.go; owner decision 1341):
//	           network_quota_state's count (§20.7), evs's nightly count moved by its usage
//	           batches' deltas, the search index's objects among them, from which a deletion a preservation hold
//	           stops has left at its move to held (owner decision 184)
//	suspended  a network whose hosted storage is on credits, holds more than its plan includes, and whose compute account
//	           is suspended
//	           (§9.9) has its hosted store read-only: GetQuotaOverLimit names it in the storage map whatever
//	           enforce_sidecar_limits says, since an unpaid balance is no plan limit that ships dark, so evs refuses
//	           payload-adding uploads and pushes and passes reads, exports, deletes, erasures, maintenance pushes and the
//	           migration wizard's reads and frees (evsservice/quota_gate.go); a top-up that lifts the account out of
//	           suspension takes it off the list at the next reread, and nothing is deleted by it. At or under what the
//	           plan includes nothing is refused, whatever the account owes
//
// Who is on credits (§48.11's "Who stores where", "What changes for Team" and the retention reserve's "Where it
// applies" and "A fall from a paid plan"; Q-TIER-31, Q-TIER-32, Q-TIER-36; tier-storage-plan-rules): a network that
// has a compute_tier row in any state, a compute plan now or a fall from one, or a Team balance whose window has
// started, a Team now, its pooled storage and storage meter given way to the charge, or a fall from one. So the hosted
// copies a Community or Pro network keeps after a fall from a compute plan or a Team stay charged and reserved, with
// no 90-day or 30-day keep (network_storage_plan_model.go reads the same rule per network). So is a network whose log is
// with us and that had Pro, or moved its log here (networkLogOnCreditsSql). Hosted bytes a plan included before entry 23
// and no credits pay for, those of a Pro network whose log is with its own devices, are not charged.
//
// Both reads need MG2's network_quota_state and MG-C1's compute tables: a binary that links either not reads nothing
// here. A Team is read only where MG6's transfer_balance.tier is linked.

// Refused: this binary does not link the tables the storage charge reads.
var ErrNetworkStorageChargeUnavailable = errors.New("network storage charge: this binary does not link network_quota_state and the compute ledger")

// The predicate, over network_quota_state AS state, of a network whose hosted storage is on credits above what its plan
// includes, now the
// statement's argument numbered nowArg. With entry 23's plan rules off (a test of the rules before them), a compute
// plan's alone, its tier not ended.
func networkStorageOnCreditsSql(nowArg int) string {
	if !networkStoragePlanRulesOn {
		return fmt.Sprintf(`EXISTS (
			SELECT 1
			FROM compute_tier tier
			WHERE tier.network_id = state.network_id AND tier.state = ANY(ARRAY[%d, %d, %d]::smallint[]) AND $%d::timestamp IS NOT NULL
		)`, networkStorageHostedTierStates[0], networkStorageHostedTierStates[1], networkStorageHostedTierStates[2], nowArg)
	}
	// now is typed even where MG6 is not linked and nothing else reads it; never null, so the clause is false
	team := fmt.Sprintf(` OR $%d::timestamp IS NULL`, nowArg)
	if server.SidecarMg6Linked() {
		team = fmt.Sprintf(` OR EXISTS (
			SELECT 1
			FROM transfer_balance team
			WHERE team.network_id = state.network_id AND team.pro = true AND team.tier = 'team' AND team.start_time <= $%d
		)`, nowArg)
	}
	return `(EXISTS (
		SELECT 1
		FROM compute_tier tier
		WHERE tier.network_id = state.network_id
	)` + team + ` OR ` + networkLogOnCreditsSql(`state.network_id`, fmt.Sprintf(`$%d`, nowArg)) + `)`
}

func networkStorageChargeLinked() bool {
	return server.SidecarMg2Linked() && server.SidecarMgC1Linked()
}

// One network's place in the hosted store's hourly sample.
type NetworkStorageChargeSample struct {
	NetworkId server.Id
	// The network's logical stored bytes, §20.7's count, above what its plan includes: what the credit pays for.
	StoredByteCount int64
}

// Up to limit networks whose hosted storage is on credits and holds more than their plan includes, in network order
// after after (nil: from the first), each with the bytes above it: sidecar/work's compute_storage's sample (§48.11). A
// network it does not name has no charge that hour, and its reserve goes back to its balance. One statement a page, each
// filled after the networks under their amount are left out, since a short page ends the sample.
func NetworkStorageChargeSampleNetworks(ctx context.Context, after *server.Id, limit int) (samples []*NetworkStorageChargeSample, returnErr error) {
	if !networkStorageChargeLinked() {
		return nil, ErrNetworkStorageChargeUnavailable
	}
	if limit <= 0 {
		return nil, fmt.Errorf("a page of %d networks", limit)
	}
	samples = []*NetworkStorageChargeSample{}
	server.Db(ctx, func(conn server.PgConn) {
		args := []any{limit, server.NowUtc()}
		cursor := ``
		if after != nil {
			args = append(args, *after)
			cursor = ` AND state.network_id > $3`
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, stored_byte_count - included_byte_count
				FROM (`+networkStorageAboveIncludedSql(2, cursor)+`) above
				ORDER BY network_id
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

// Adds the refusals of the networks whose credit does not pay to overLimit's storage map, keeping a refusal already
// there.
func addQuotaStorageUnpaid(overLimit *sidecar.QuotaOverLimit, unpaid map[server.Id]*sidecar.QuotaRefusal) {
	for networkId, refusal := range unpaid {
		if _, ok := overLimit.StorageNetworkIdRefusals[connect.Id(networkId)]; !ok {
			overLimit.StorageNetworkIdRefusals[connect.Id(networkId)] = refusal
		}
	}
}
