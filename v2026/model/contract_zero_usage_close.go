// A zero-usage contract is deleted in the transaction that settles it (owner,
// 2026-12-17: "i believe zero usage contracts are not used and can be
// immediately dropped", then "i think the rule for zero usage contracts can be
// just delete on close. we don't need anything more complex than that").
//
// A contract is zero-usage when nobody counted a byte on it and nothing reads
// it once it is settled:
//   - it settled ordinarily: outcome settled, never disputed, not an expiry's
//     unverified settlement, and its usage snapshot is exactly zero-byte with
//     no expiry, exclusion or legacy exclusion, so it credits nothing;
//   - both parties' closes are finals of zero acknowledged bytes, neither a
//     checkpoint nor a legacy lower bound, so it bills nothing;
//   - its sender's own final report says it sent nothing, acknowledged or
//     not, and no report of it counts a byte (contract_close_report_evidence).
//     That is the zero-carry judge's idle session (providerZeroCarryIdleSql),
//     which the judge never counts. A sender that sent bytes nobody
//     acknowledged, which a provider that carries nothing leaves behind, keeps
//     its contract, as does a legacy report that left no evidence. On Main
//     (2026-12-16 sample) the receiver of almost every such contract never saw
//     it: the sender's zero final settled it (contractSenderZeroFinalUnreported);
//   - it has no sweep, no extender party and no provider-work reservation, and
//     every escrow of it is a Redis reservation that pays out nothing: the
//     debit journal row this settlement wrote releases the reservation, and
//     the flush's escrow update then matches no row, as it does for a reaped
//     contract (subscription_transfer_debit.go).
//
// The contract goes with its closes, its close reports and its escrows, in one
// statement of the settlement's transaction, after the outcome claim and its
// provider-work receipt. Its close evidence stays: it is immutable and keeps
// its own window, and an exact retry of a report is still answered from it.
// The usage archive keeps no copy of its zero-byte snapshot
// (ProviderUsageArchiveCaptureFunctionBodySql). A later report of the contract
// is refused as not found, a no-record answer reads unknown, and the expiry
// sweep counts a contract gone under it as settled.
//
// Readers (docs/DB-GROWTH-1217.md, the zero-usage section): every reader that
// sums, pays, bills, awards or proves reads sweeps, nonzero bytes, the
// evidence, or snapshots with bytes, and none of those changes. The counts of
// contracts change: provider stats' contract and client counts, the 24-hour
// contract gauge, and the degradation valve's creations and closes (its ratio
// stays above 0.8 at the zero-usage share).
//
// Deleted rows on a day's live partitions are reused by that day's inserts
// once vacuum has passed, so the day's partitions grow by less, where a delete
// after the day returns nothing until the day retires.
package model

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
)

// Zero-usage contracts deleted in their settlement's transaction.
var contractZeroUsageDeletedCounter server.TxCommitCounter

var contractZeroUsageDeletedMetric = prometheus.NewCounterFunc(prometheus.CounterOpts{
	Name: "urnetwork_contract_zero_usage_deleted_total",
	Help: "Zero-usage contracts deleted with their closes, close reports and escrows in the transaction that settled them (owner 2026-12-17), observed after a successful commit.",
}, func() float64 { return float64(contractZeroUsageDeletedCounter.ConfirmedCount()) })

func init() {
	prometheus.MustRegister(contractZeroUsageDeletedMetric)
}

// Deletes the contract $1 when it is zero-usage, with its close reports,
// closes and escrows, each bound to the contract's day. The checks read the
// rows the settlement's own transaction wrote and locked. Returns the rows
// deleted from each table; all zero when the contract is not zero-usage.
var contractZeroUsageDeleteSql = boundContractIdEqualities(`
	WITH target AS MATERIALIZED (
		SELECT contract.contract_id
		FROM transfer_contract AS contract
		WHERE
			contract_id=$1 AND
			contract.outcome = '`+string(ContractOutcomeSettled)+`' AND
			NOT contract.dispute AND
			NOT contract.usage_unverified AND
			jsonb_typeof(contract.provider_usage) = 'object' AND
			jsonb_typeof(contract.provider_usage->'byte_count') = 'number' AND
			contract.provider_usage->'byte_count' = '0'::jsonb AND
			contract.provider_usage->'expiry' IS NULL AND
			contract.provider_usage->'excluded_reason' IS NULL AND
			contract.provider_usage->'legacy_exclusion' IS NULL AND
			(
				SELECT
					count(*) = 2 AND
					count(DISTINCT party) = 2 AND
					bool_and(
						party IN ('`+ContractPartySource+`', '`+ContractPartyDestination+`') AND
						used_transfer_byte_count = 0 AND
						NOT checkpoint AND
						legacy_checkpoint_byte_count IS NULL
					)
				FROM contract_close
				WHERE contract_id=$1
			) AND
			`+providerZeroCarryIdleSql("contract")+` AND
			NOT EXISTS (
				SELECT 1 FROM contract_close_report_evidence AS counted_evidence
				WHERE counted_evidence.contract_id = contract.contract_id
				AND (counted_evidence.acked_byte_count <> 0 OR counted_evidence.unacked_byte_count <> 0)
			) AND
			NOT EXISTS (SELECT 1 FROM transfer_escrow_sweep WHERE contract_id=$1) AND
			NOT EXISTS (SELECT 1 FROM contract_extender WHERE contract_id=$1) AND
			NOT EXISTS (
				SELECT 1 FROM transfer_escrow
				WHERE contract_id=$1 AND (NOT redis_reserved OR COALESCE(payout_byte_count, 0) <> 0)
			) AND
			NOT EXISTS (
				SELECT 1 FROM provider_work_reservation_original AS work
				WHERE work.contract_id = contract.contract_id
			)
	), deleted_report AS (
		DELETE FROM contract_close_report
		WHERE contract_id=$1 AND EXISTS (SELECT 1 FROM target)
		RETURNING 1
	), deleted_close AS (
		DELETE FROM contract_close
		WHERE contract_id=$1 AND EXISTS (SELECT 1 FROM target)
		RETURNING 1
	), deleted_escrow AS (
		DELETE FROM transfer_escrow
		WHERE contract_id=$1 AND EXISTS (SELECT 1 FROM target)
		RETURNING 1
	), deleted_contract AS (
		DELETE FROM transfer_contract
		WHERE contract_id=$1 AND EXISTS (SELECT 1 FROM target)
		RETURNING 1
	)
	SELECT
		(SELECT count(*) FROM deleted_contract),
		(SELECT count(*) FROM deleted_close),
		(SELECT count(*) FROM deleted_report),
		(SELECT count(*) FROM deleted_escrow)
`, "contract_id=$1", 9)

// The rows deleteZeroUsageContractInTx deleted, by table.
type contractZeroUsageDeleted struct {
	contracts int64
	closes    int64
	reports   int64
	escrows   int64
}

// Deletes contractId in tx when it is zero-usage. The caller has claimed its
// settled outcome in tx, under the contract lock, and writes nothing of it
// after.
func deleteZeroUsageContractInTx(ctx context.Context, tx server.PgTx, contractId server.Id) (deleted contractZeroUsageDeleted) {
	server.Raise(tx.QueryRow(ctx, renderContractIdDays(contractZeroUsageDeleteSql, contractId), contractId).Scan(
		&deleted.contracts,
		&deleted.closes,
		&deleted.reports,
		&deleted.escrows,
	))
	if 0 < deleted.contracts {
		server.AddTxCommitCount(tx, &contractZeroUsageDeletedCounter, uint64(deleted.contracts))
	}
	return
}
