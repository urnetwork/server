// The close set's readers of an epoch's usage and of a provider's last day
// (contract_hot_close.go; docs/HOT-CONTRACT-CLOSE.md, phase 2). Each side
// statement takes contract ids from contract_close_set by close time, and reads
// each contract by its primary key with the previous statement's condition as
// one test outside every index condition.
//
// The epoch reads. Their statement has three close-time access paths, and the
// census three more:
//   - the window's credited contracts (transfer_contract_closed_usage): the
//     close set's window, then each contract by its primary key;
//   - the undated credited probe and the unassigned canceled arm
//     (transfer_contract_usage_missing_time): contract_close_unstamped, which
//     holds every contract with an outcome and no close time;
//   - the open arm (transfer_contract_outcome_null): contract_open_set, then
//     each contract by its primary key for its close time, which a disputed
//     one can have;
//   - the canceled arm: the close set alone.
//
// The arms move in two steps. The probe, the unassigned canceled arm and the
// open arm take their side tables as soon as the fill has completed the open and
// unstamped sets. From then on an epoch read needs
// transfer_contract_closed_usage and none of the open contracts' indexes, so
// those can be dropped weeks before the close set is complete. Without that
// step, a probe that normally finds nothing would walk every contract once its
// index is gone.
//
// The window's arms keep transfer_contract_closed_usage for as long as it is
// there, however much the close set holds. A contract's usage is in the contract
// alone, so the close set costs a primary key lookup for each one: on Main four
// minutes of fresh closes took 5 s that way, and four minutes of closes days old
// did not finish in 30 s, where the index's bitmap reads twelve in 12 to 27 s
// (December 2026). They move when the index is gone, which is not dropped before
// another read is as fast, timed on Main (docs/HOT-CONTRACT-CLOSE.md, section 3
// and phase 5).
//
// Each choice looks at the indexes themselves, valid ones only. With neither
// the index nor a complete side table a read is refused, and tried again as any
// failed read is, because the statement would read every contract there is.
//
// A whole window. The previous statement reads its contracts in one
// block-ordered bitmap pass, since their pages are scattered in close-time
// order (stEpochProviderUsageWholeWindowSettings). The close set gives no
// bitmap of the contracts' pages, so its whole-window statement sorts the
// window's ids first: a contract id leads with its creation millisecond, and a
// day's leaf is written in creation order, so reading the contracts in id order
// reads their pages nearly in block order, each once while it is cached. A
// whole epoch in one snapshot, which only the v1 census still reads, sorts its
// ids on disk.
package model

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
)

// The undated credited probe: at most one contract, by its id.
const stEpochUsageMissingTimeLegacySql = `
		 FROM transfer_contract WHERE close_time IS NULL
			AND outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')
		 ORDER BY contract_id LIMIT 1)`

const stEpochUsageMissingTimeSideSql = `
		 FROM (SELECT contract_id, outcome, NULL::timestamp AS close_time FROM contract_close_unstamped) AS unstamped
		 WHERE outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')
		 ORDER BY contract_id LIMIT 1)`

// The window's credited contracts, and what follows them up to their
// conditions.
const stEpochUsageWindowLegacySql = `
	FROM transfer_contract AS source
	LEFT JOIN st_provider_usage_archive AS archive ON archive.contract_id=source.contract_id
		AND $1 <= archive.close_time AND archive.close_time < $2
	WHERE NOT EXISTS (SELECT 1 FROM missing_time)
		AND $1 <= source.close_time AND source.close_time < $2
		AND source.outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')`

// The same from the close set. sideOrder orders the ids, or is empty.
func stEpochUsageWindowSideSql(sideOrder string) string {
	return `
	FROM (
		SELECT contract_id FROM contract_close_set
		WHERE $1 <= close_time AND close_time < $2
			AND outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')
			AND NOT EXISTS (SELECT 1 FROM missing_time)` + sideOrder + `
		OFFSET 0
	) AS side
	CROSS JOIN LATERAL (
		SELECT * FROM transfer_contract
		WHERE transfer_contract.contract_id = side.contract_id
			AND ($1 <= close_time AND close_time < $2
				AND outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')) IS TRUE
		OFFSET 0
	) AS source
	LEFT JOIN st_provider_usage_archive AS archive ON archive.contract_id=source.contract_id
		AND $1 <= archive.close_time AND archive.close_time < $2`
}

// The order of a whole window's ids: their contracts' creation, near their
// heap order.
const stEpochUsageWholeWindowSideOrderSql = `
		ORDER BY contract_id`

// The statement with the undated probe from the unstamped set.
func stEpochUsageOpenSideSql(statement string) string {
	return contractHotCloseRewrite(statement, stEpochUsageMissingTimeLegacySql, stEpochUsageMissingTimeSideSql)
}

// The same with the window from the close set too.
func stEpochUsageSideSql(statement string, sideOrder string) string {
	return contractHotCloseRewrite(stEpochUsageOpenSideSql(statement),
		stEpochUsageWindowLegacySql, stEpochUsageWindowSideSql(sideOrder))
}

// The census over usage, with its open and unassigned canceled arms from the
// open and unstamped sets.
func stEpochOriginalUsageOpenSideSql(usage string) string {
	return contractHotCloseRewrite(contractHotCloseRewrite(contractHotCloseRewrite(
		stEpochProviderOriginalUsageSql, stEpochProviderUsageSql, usage), `
   (SELECT contract_id, 'open'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome IS NULL AND create_time < $2 ORDER BY contract_id LIMIT 1025)`, `
   (SELECT contract.contract_id, 'open'::text AS disposition, contract.close_time, NULL::jsonb FROM (
     SELECT contract_id FROM contract_open_set WHERE create_time < $2 ORDER BY contract_id LIMIT 1025
    ) AS side
    CROSS JOIN LATERAL (
     SELECT contract_id, close_time FROM transfer_contract
     WHERE transfer_contract.contract_id = side.contract_id AND (outcome IS NULL AND create_time < $2) IS TRUE
     OFFSET 0
    ) AS contract
    ORDER BY contract.contract_id)`), `
   (SELECT contract_id, 'unassigned_canceled'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome='canceled' AND close_time IS NULL ORDER BY close_time,contract_id LIMIT 1025)`, `
   (SELECT contract_id, 'unassigned_canceled'::text AS disposition, NULL::timestamp AS close_time, NULL::jsonb FROM contract_close_unstamped
    WHERE outcome='canceled' ORDER BY contract_id LIMIT 1025)`)
}

var (
	stEpochProviderUsageSideSql      = stEpochUsageSideSql(stEpochProviderUsageSql, "")
	stEpochProviderUsageWholeSideSql = stEpochUsageSideSql(stEpochProviderUsageSql, stEpochUsageWholeWindowSideOrderSql)

	stEpochAmendedUsageSideSql      = stEpochUsageSideSql(stEpochAmendedUsageSql, "")
	stEpochAmendedUsageWholeSideSql = stEpochUsageSideSql(stEpochAmendedUsageSql, stEpochUsageWholeWindowSideOrderSql)

	// the count stops at its bound, so it takes the ids unsorted
	stEpochProviderUsageBoundSideSql = contractHotCloseRewrite(stEpochProviderUsageBoundSql, stEpochProviderUsageSql, stEpochProviderUsageSideSql)

	stEpochProviderOriginalUsageSideSql = contractHotCloseRewrite(stEpochOriginalUsageOpenSideSql(stEpochProviderUsageSideSql), `
   (SELECT contract_id, 'canceled'::text AS disposition, close_time, NULL::jsonb FROM transfer_contract
    WHERE outcome='canceled' AND $1<=close_time AND close_time<$2 ORDER BY close_time,contract_id LIMIT 1025)`, `
   (SELECT contract_id, 'canceled'::text AS disposition, close_time, NULL::jsonb FROM contract_close_set
    WHERE outcome='canceled' AND $1<=close_time AND close_time<$2 ORDER BY close_time,contract_id LIMIT 1025)`)

	// until the close set covers the window
	stEpochProviderUsageOpenSideSql         = stEpochUsageOpenSideSql(stEpochProviderUsageSql)
	stEpochAmendedUsageOpenSideSql          = stEpochUsageOpenSideSql(stEpochAmendedUsageSql)
	stEpochProviderUsageBoundOpenSideSql    = contractHotCloseRewrite(stEpochProviderUsageBoundSql, stEpochProviderUsageSql, stEpochProviderUsageOpenSideSql)
	stEpochProviderOriginalUsageOpenSideSql = stEpochOriginalUsageOpenSideSql(stEpochProviderUsageOpenSideSql)
)

// Plans a whole window's side statement. Each contract is one primary key
// lookup, so index scans stay on; the lookup's join is a nested loop whatever
// the settings, and with nested loops off no other join is one, so the archive
// is hashed, as in the previous statement, and never probed once per contract.
// One backend and a custom plan for the previous statement's reasons.
var stEpochProviderUsageWholeWindowSideSettings = []string{
	`SET LOCAL enable_nestloop = off`,
	`SET LOCAL enable_seqscan = off`,
	`SET LOCAL max_parallel_workers_per_gather = 0`,
	`SET LOCAL plan_cache_mode = force_custom_plan`,
}

// The statements of one read of an epoch's usage window, and how a whole
// window's are planned.
type stEpochUsageStatements struct {
	bound             string
	usage             string
	wholeUsage        string
	originalUsage     string
	amendedUsage      string
	wholeAmendedUsage string

	wholeWindowSettings []string
}

var (
	stEpochUsageLegacyStatements = &stEpochUsageStatements{
		bound:               stEpochProviderUsageBoundSql,
		usage:               stEpochProviderUsageSql,
		wholeUsage:          stEpochProviderUsageSql,
		originalUsage:       stEpochProviderOriginalUsageSql,
		amendedUsage:        stEpochAmendedUsageSql,
		wholeAmendedUsage:   stEpochAmendedUsageSql,
		wholeWindowSettings: stEpochProviderUsageWholeWindowSettings,
	}
	stEpochUsageOpenSideStatements = &stEpochUsageStatements{
		bound:               stEpochProviderUsageBoundOpenSideSql,
		usage:               stEpochProviderUsageOpenSideSql,
		wholeUsage:          stEpochProviderUsageOpenSideSql,
		originalUsage:       stEpochProviderOriginalUsageOpenSideSql,
		amendedUsage:        stEpochAmendedUsageOpenSideSql,
		wholeAmendedUsage:   stEpochAmendedUsageOpenSideSql,
		wholeWindowSettings: stEpochProviderUsageWholeWindowSettings,
	}
	stEpochUsageSideStatements = &stEpochUsageStatements{
		bound:               stEpochProviderUsageBoundSideSql,
		usage:               stEpochProviderUsageSideSql,
		wholeUsage:          stEpochProviderUsageWholeSideSql,
		originalUsage:       stEpochProviderOriginalUsageSideSql,
		amendedUsage:        stEpochAmendedUsageSideSql,
		wholeAmendedUsage:   stEpochAmendedUsageWholeSideSql,
		wholeWindowSettings: stEpochProviderUsageWholeWindowSideSettings,
	}
)

// Whether the valid indexes of transfer_contract include the window's, and both
// of the open side's. A partitioned index is valid once every leaf has its part,
// so one under construction, as after an undone drop, does not count.
const stEpochUsageIndexesSql = `
	SELECT
		count(*) FILTER (WHERE pg_class.relname = 'transfer_contract_closed_usage') = 1,
		count(*) FILTER (WHERE pg_class.relname IN ('transfer_contract_usage_missing_time', 'transfer_contract_outcome_null')) = 2
	FROM pg_index
	INNER JOIN pg_class ON pg_class.oid = pg_index.indexrelid
	WHERE pg_index.indrelid = to_regclass('public.transfer_contract') AND pg_index.indisvalid
`

// The statements for a window from windowStart. Call it before acquiring the
// connection the read runs on. It reads the catalog each time, once for a slice
// of minutes of reading, so the slice after a drop has the right statements. A
// drop cannot pass a running slice, which holds transfer_contract's lock, and
// one that commits between this choice and the slice's start costs that slice
// its transaction_timeout and another attempt.
// Both decisions count, so a legacy read of either side shows.
func stEpochUsageStatementsFor(ctx context.Context, windowStart time.Time) (*stEpochUsageStatements, error) {
	var windowIndexed, openSideIndexed bool
	if err := contractHotCloseRecover(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, stEpochUsageIndexesSql).Scan(&windowIndexed, &openSideIndexed))
		})
	}); err != nil {
		return nil, fmt.Errorf("read the contract indexes of an epoch's usage: %w", err)
	}
	closeSetHolds := contractHotCloseReads.closeSetHolds(ctx, windowStart)
	openSetReady := contractHotCloseReads.openSetReady(ctx)
	path := contractHotCloseReadLegacy
	if closeSetHolds {
		path = contractHotCloseReadIndex
	}
	var statements *stEpochUsageStatements
	switch {
	case windowIndexed && openSetReady:
		statements = stEpochUsageOpenSideStatements
	case windowIndexed && openSideIndexed:
		statements = stEpochUsageLegacyStatements
	case !windowIndexed && openSetReady && closeSetHolds:
		statements, path = stEpochUsageSideStatements, contractHotCloseReadSideTable
	default:
		return nil, fmt.Errorf("epoch usage from %s refused, it would read every contract: transfer_contract_closed_usage valid %t, the open side's indexes valid %t, open set complete %t, close set complete for the window %t",
			windowStart.UTC().Format(time.RFC3339), windowIndexed, openSideIndexed, openSetReady, closeSetHolds)
	}
	contractHotCloseReadsCounter.WithLabelValues(contractHotCloseSideClose, path).Inc()
	return statements, nil
}

// Plans the rest of tx's statements as whole-window reads.
func (self *stEpochUsageStatements) planWholeWindowInTx(ctx context.Context, tx server.PgTx) error {
	for _, setting := range self.wholeWindowSettings {
		if _, err := tx.Exec(ctx, setting); err != nil {
			return err
		}
	}
	return nil
}

// The window's contracts of the candidate row aliased candidate, as
// providerZeroCarryWindowSql selects them, over a contract aliased alias: their
// ids from the close set through its destination index, then each contract by
// its primary key with the window's condition. The creation time is not in the
// close set, so a limit goes after the join, never on the ids; they come in
// close-time order as alias_side, so the join stops at the limit. sideCondition
// bounds the ids further, or is empty.
func providerZeroCarryWindowSideSql(alias string, sideCondition string) string {
	return fmt.Sprintf(`(
						SELECT contract_id, close_time FROM contract_close_set
						WHERE destination_id = candidate.client_id
							AND close_time >= candidate.evidence_from
							AND close_time <= $3
							AND contract_id >= $4%[2]s
					) AS %[1]s_side
					CROSS JOIN LATERAL (
						SELECT * FROM transfer_contract
						WHERE transfer_contract.contract_id = %[1]s_side.contract_id
							AND (%[3]s) IS TRUE
						OFFSET 0
					) AS %[1]s`, alias, sideCondition, providerZeroCarryWindowSql("transfer_contract"))
}

// The newest contracts of a candidate's window, up to the read limit.
func providerZeroCarryRecentRewrite(statement string) string {
	return contractHotCloseRewrite(statement, `
					FROM transfer_contract AS contract
					WHERE `+providerZeroCarryWindowSql("contract")+`
					ORDER BY contract.close_time DESC
					LIMIT $5`, `
					FROM `+providerZeroCarryWindowSideSql("contract", "")+`
					ORDER BY contract_side.close_time DESC
					LIMIT $5`)
}

// providerZeroCarryEvidenceSql from the close set.
func providerZeroCarryEvidenceSideSql() string {
	return providerZeroCarryRecentRewrite(providerZeroCarryEvidenceSql())
}

// providerZeroCarryConfirmationSql from the close set, its search past the read
// limit too.
func providerZeroCarryConfirmationSideSql() string {
	return contractHotCloseRewrite(providerZeroCarryRecentRewrite(providerZeroCarryConfirmationSql()), `
				FROM transfer_contract AS older
				WHERE $5 <= confirmed.row_count
				AND `+providerZeroCarryWindowSql("older")+`
				AND older.close_time < confirmed.oldest_close_time
				ORDER BY older.close_time DESC
				LIMIT $6`, `
				FROM `+providerZeroCarryWindowSideSql("older", `
							AND close_time < confirmed.oldest_close_time`)+`
				WHERE $5 <= confirmed.row_count
				ORDER BY older_side.close_time DESC
				LIMIT $6`)
}

type providerZeroCarryStatements struct {
	evidence     func() string
	confirmation func() string
}

// The judge's contract statements for windows that start at or after
// windowStart. Call it before acquiring the connection they run on. The judge
// reads a replica where there is one: a close and its close set row commit
// together, so whatever the replica has replayed holds both or neither.
func providerZeroCarryStatementsFor(ctx context.Context, windowStart time.Time) providerZeroCarryStatements {
	if contractHotCloseReads.closeSetCovers(ctx, windowStart) {
		return providerZeroCarryStatements{
			evidence:     providerZeroCarryEvidenceSideSql,
			confirmation: providerZeroCarryConfirmationSideSql,
		}
	}
	return providerZeroCarryStatements{
		evidence:     providerZeroCarryEvidenceSql,
		confirmation: providerZeroCarryConfirmationSql,
	}
}
