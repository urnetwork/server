// The readers the side tables of a HOT contract close serve, each with its
// previous statement and its side statement (docs/HOT-CONTRACT-CLOSE.md,
// phase 1). Each side statement is derived from the previous one by replacing
// only its access path, so everything a reader does after it finds its rows
// stays byte for byte the same, and a reader picks one by the state row
// (contract_hot_close.go) before it acquires the connection the read runs on.
//
// The side tables are exact: the capture writes them in the transaction of
// every change to transfer_contract, the fill copies the contracts that were
// open before the triggers under a share lock of each, and a contract day's
// partitions are dropped only once the reaper has deleted every row, each
// delete capturing (docs/HOT-CONTRACT-CLOSE.md, "Why the side tables are
// exact"). So a reader that needs only the side table's columns reads the side
// table alone (the close-time keys of the rollups, the payer's open bytes), or
// takes its contracts from it and only their sizes from the contracts (the
// provider stats' closed contracts), and a reader that needs more takes the
// side table's ids, in the previous statement's order and limit, and reads each
// contract by its primary key with the previous statement's condition as one
// test outside every index condition (the force-close pages, the deadline
// scan, the payer's due contracts).
package model

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// statement with old replaced by new, which must occur exactly once: a side
// statement never silently keeps the previous access path.
func contractHotCloseRewrite(statement string, old string, new string) string {
	if count := strings.Count(statement, old); count != 1 {
		panic(fmt.Errorf("contract hot close rewrite: the previous access path occurs %d times", count))
	}
	return strings.Replace(statement, old, new, 1)
}

// The force-close open page's rows from the open set: the undisputed open
// contracts in (create_time, contract_id) order after the cursor, a page of
// them, each read by its primary key with the page's condition.
var forceCloseOpenContractPageSideSql = contractHotCloseRewrite(forceCloseOpenContractPageSql, `
                    SELECT contract_id,source_id,destination_id,dispute,create_time,usage_unverified,expiration_time
                    FROM transfer_contract
                    WHERE open AND (create_time,contract_id)>($5,$6) AND create_time <= $7
                    ORDER BY create_time,contract_id LIMIT $4`, `
                    SELECT contract.contract_id,contract.source_id,contract.destination_id,contract.dispute,contract.create_time,contract.usage_unverified,contract.expiration_time
                    FROM (
                        SELECT contract_id FROM contract_open_set
                        WHERE NOT dispute AND (create_time,contract_id)>($5,$6) AND create_time <= $7
                        ORDER BY create_time,contract_id LIMIT $4
                    ) AS side
                    CROSS JOIN LATERAL (
                        SELECT contract_id,source_id,destination_id,dispute,create_time,usage_unverified,expiration_time
                        FROM transfer_contract
                        WHERE transfer_contract.contract_id = side.contract_id AND
                            (open AND (create_time,contract_id)>($5,$6) AND create_time <= $7) IS TRUE
                        OFFSET 0
                    ) AS contract
                    ORDER BY contract.create_time,contract.contract_id`)

// The force-close disputed page's rows from the open set, as the open page's.
var forceCloseDisputedContractPageSideSql = contractHotCloseRewrite(forceCloseDisputedContractPageSql, `
                    SELECT contract_id,source_id,destination_id,create_time,usage_unverified,expiration_time
                    FROM transfer_contract
                    WHERE dispute AND outcome IS NULL AND (create_time,contract_id)>($3,$4) AND create_time <= $5
                    ORDER BY create_time,contract_id LIMIT $2`, `
                    SELECT contract.contract_id,contract.source_id,contract.destination_id,contract.create_time,contract.usage_unverified,contract.expiration_time
                    FROM (
                        SELECT contract_id FROM contract_open_set
                        WHERE dispute AND (create_time,contract_id)>($3,$4) AND create_time <= $5
                        ORDER BY create_time,contract_id LIMIT $2
                    ) AS side
                    CROSS JOIN LATERAL (
                        SELECT contract_id,source_id,destination_id,create_time,usage_unverified,expiration_time
                        FROM transfer_contract
                        WHERE transfer_contract.contract_id = side.contract_id AND
                            (dispute AND outcome IS NULL AND (create_time,contract_id)>($3,$4) AND create_time <= $5) IS TRUE
                        OFFSET 0
                    ) AS contract
                    ORDER BY contract.create_time,contract.contract_id`)

// The force-close pages' statements for this read.
func forceCloseContractPageStatements(ctx context.Context) (openPage string, disputedPage string) {
	if contractHotCloseReads.openSetReady(ctx) {
		return forceCloseOpenContractPageSideSql, forceCloseDisputedContractPageSideSql
	}
	return forceCloseOpenContractPageSql, forceCloseDisputedContractPageSql
}

// The deadline scan's previous statement (ReadOpenContractDeadlines), through
// transfer_contract_outcome_null.
func openContractDeadlinesSql(order string) string {
	return `SELECT contract_id,create_time,expiration_time FROM transfer_contract
				WHERE outcome IS NULL AND contract_id>$1 AND contract_id<$2
				ORDER BY contract_id ` + order + ` LIMIT $3`
}

// The deadline scan from the open set: a page of its ids in the range, in the
// scan's order, each read by its primary key with the scan's condition.
func openContractDeadlinesSideSql(order string) string {
	return `SELECT contract.contract_id,contract.create_time,contract.expiration_time
				FROM (
					SELECT contract_id FROM contract_open_set
					WHERE contract_id>$1 AND contract_id<$2
					ORDER BY contract_id ` + order + ` LIMIT $3
				) AS side
				CROSS JOIN LATERAL (
					SELECT contract_id,create_time,expiration_time FROM transfer_contract
					WHERE transfer_contract.contract_id = side.contract_id AND
						(outcome IS NULL AND contract_id>$1 AND contract_id<$2) IS TRUE
					OFFSET 0
				) AS contract
				ORDER BY contract.contract_id ` + order
}

// The open contract statistics from the open set: the newest undisputed open
// contracts and the disputed ones, each bounded as before. The counts read
// the side table alone.
var openContractStatsSideSql = contractHotCloseRewrite(contractHotCloseRewrite(openContractStatsSql, `
		SELECT contract_id FROM transfer_contract WHERE open
		ORDER BY create_time DESC LIMIT $1`, `
		SELECT contract_id FROM contract_open_set WHERE NOT dispute
		ORDER BY create_time DESC LIMIT $1`), `
		SELECT 1 FROM transfer_contract WHERE dispute AND outcome IS NULL LIMIT $1`, `
		SELECT 1 FROM contract_open_set WHERE dispute LIMIT $1`)

// Whether the open set is complete in the snapshot of query: for a read on a
// replica, which may trail the primary the process switch reads. Two short
// reads; the previous statement when the state table or row is absent.
func contractOpenSetReadyIn(ctx context.Context, query server.PgCanQuery) (bool, error) {
	present := false
	presence, err := query.Query(ctx, `SELECT to_regclass('public.contract_hot_close_state') IS NOT NULL`)
	if err != nil {
		return false, err
	}
	if presence.Next() {
		err = presence.Scan(&present)
	}
	presence.Close()
	if err == nil {
		err = presence.Err()
	}
	if err != nil || !present {
		return false, err
	}
	rows, err := query.Query(ctx, `
		SELECT open_set_complete_time IS NOT NULL AND open_set_complete_time <= statement_timestamp() AT TIME ZONE 'UTC'
		FROM contract_hot_close_state WHERE singleton
	`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	ready := false
	if rows.Next() {
		if err := rows.Scan(&ready); err != nil {
			return false, err
		}
	}
	return ready, rows.Err()
}

// The payer's undisputed open bytes from the open set alone, through its
// payer index (transfer_byte_count is included): exact, as the side table is.
var openTransferByteCountSideSql = contractHotCloseRewrite(openTransferByteCountSql, `
			FROM transfer_contract
			WHERE
			    payer_network_id = $1 AND
			    -- Isolate this payer aggregate from every false-zero global,
			    -- pair, or create-time partial index.
			    (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)`, `
			FROM contract_open_set
			WHERE
			    payer_network_id = $1 AND
			    NOT dispute`)

// A page of the payer's due contracts from the open set: its undisputed
// contracts through the payer index, the due bound on the side table's
// deadline and creation (both set at creation), each read by its primary key
// with the page's condition.
var payerDueContractsSideSql = contractHotCloseRewrite(payerDueContractsSql, `SELECT contract_id,create_time,expiration_time FROM transfer_contract
	WHERE payer_network_id=$1 AND (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		AND (expiration_time<=$2 OR (expiration_time IS NULL AND create_time<=$3))
	LIMIT $4`, `SELECT contract.contract_id,contract.create_time,contract.expiration_time
	FROM (
		SELECT contract_id FROM contract_open_set
		WHERE payer_network_id=$1 AND NOT dispute
			AND (expiration_time<=$2 OR (expiration_time IS NULL AND create_time<=$3))
		LIMIT $4
	) AS side
	CROSS JOIN LATERAL (
		SELECT contract_id,create_time,expiration_time FROM transfer_contract
		WHERE transfer_contract.contract_id = side.contract_id AND
			(payer_network_id=$1 AND (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
				AND (expiration_time<=$2 OR (expiration_time IS NULL AND create_time<=$3))) IS TRUE
		OFFSET 0
	) AS contract`)

func payerDueContractsStatement(ctx context.Context) string {
	if contractHotCloseReads.openSetReady(ctx) {
		return payerDueContractsSideSql
	}
	return payerDueContractsSql
}

// One keyset branch of the close-time readers from the close set alone: the
// same keys, in the same order and limit, with the side table's destination
// and outcome, which equal the contract's.
func contractCloseSetChunkBranch(columns string, outcomePredicate string, afterOp string, limit int) string {
	return fmt.Sprintf(`
				SELECT %s
				FROM contract_close_set
				WHERE
					%s AND
					(close_time, contract_id) %s ($1, $2) AND
					close_time < $3
				ORDER BY close_time, contract_id
				LIMIT %d
			`, columns, outcomePredicate, afterOp, limit)
}

// The provider transfer rollup's chunk (providerTransferRollupChunkSql) from
// the close set: the closed contracts with an outcome, and those closed
// without one, merged in one key order as before.
func providerTransferRollupChunkSideSql(resume bool) string {
	afterOp := ">="
	if resume {
		afterOp = ">"
	}
	return fmt.Sprintf(`
		/* provider_transfer_rollup */
		WITH chunk AS MATERIALIZED (
			SELECT close_time, contract_id, destination_id, unresolved
			FROM (
				(%s)
				UNION ALL
				(%s)
			) closed
			ORDER BY close_time, contract_id
			LIMIT %d
		)
		SELECT
			chunk.close_time,
			chunk.contract_id,
			chunk.destination_id,
			chunk.unresolved,
			%s
		FROM chunk
		LEFT JOIN contract_close ON
			contract_close.contract_id = chunk.contract_id AND
			contract_close.party = $4
		ORDER BY chunk.close_time, chunk.contract_id
	`,
		contractCloseSetChunkBranch("close_time, contract_id, destination_id, false AS unresolved", "outcome IS NOT NULL", afterOp, providerTransferRollupChunkSize),
		contractCloseSetChunkBranch("close_time, contract_id, destination_id, true AS unresolved", "outcome IS NULL", afterOp, providerTransferRollupChunkSize),
		providerTransferRollupChunkSize,
		contractCountedByteCountSql("contract_close.used_transfer_byte_count", contractSizeSql("contract_close.contract_id")),
	)
}

// The rollup chunk's statement for an hour from hourStart.
func providerTransferRollupChunkStatement(ctx context.Context, hourStart time.Time, resume bool) string {
	if contractHotCloseReads.closeSetCovers(ctx, hourStart) {
		return providerTransferRollupChunkSideSql(resume)
	}
	return providerTransferRollupChunkSql(resume)
}

// The close byte sum's chunk (transferCloseByteChunkSql) from the close set:
// the same keys, terminal ones only or merged with those closed without an
// outcome.
func transferCloseByteChunkSideSql(marker string, terminalOnly bool, resume bool) string {
	statement := transferCloseByteChunkSql(marker, terminalOnly, resume)
	afterOp := ">="
	if resume {
		afterOp = ">"
	}
	legacyBranch := func(outcomePredicate string) string {
		return fmt.Sprintf(`
                SELECT close_time, contract_id
                FROM transfer_contract
                WHERE
                    %s AND
                    (close_time, contract_id) %s ($1, $2) AND
                    close_time < $3
                ORDER BY close_time, contract_id
                LIMIT %d
            `, outcomePredicate, afterOp, transferCloseByteChunkSize)
	}
	sideBranch := func(outcomePredicate string) string {
		return fmt.Sprintf(`
                SELECT close_time, contract_id
                FROM contract_close_set
                WHERE
                    %s AND
                    (close_time, contract_id) %s ($1, $2) AND
                    close_time < $3
                ORDER BY close_time, contract_id
                LIMIT %d
            `, outcomePredicate, afterOp, transferCloseByteChunkSize)
	}
	statement = contractHotCloseRewrite(statement, legacyBranch("outcome IS NOT NULL"), sideBranch("outcome IS NOT NULL"))
	if !terminalOnly {
		statement = contractHotCloseRewrite(statement, legacyBranch("outcome IS NULL AND close_time IS NOT NULL"), sideBranch("outcome IS NULL"))
	}
	return statement
}

// The close byte sum chunk's statement for a cursor at afterCloseTime.
func transferCloseByteChunkStatement(ctx context.Context, afterCloseTime time.Time, marker string, terminalOnly bool, resume bool) string {
	if contractHotCloseReads.closeSetCovers(ctx, afterCloseTime) {
		return transferCloseByteChunkSideSql(marker, terminalOnly, resume)
	}
	return transferCloseByteChunkSql(marker, terminalOnly, resume)
}

// The degradation check's count of terminal outcomes claimed in the window,
// from the close set alone.
const contractDegradationCloseCountSideSql = `
	SELECT count(*)
	FROM contract_close_set
	WHERE outcome IS NOT NULL AND $1 <= close_time AND close_time < $2
`

func contractDegradationCloseCountStatement(ctx context.Context, windowStart time.Time) string {
	if contractHotCloseReads.closeSetCovers(ctx, windowStart) {
		return contractDegradationCloseCountSideSql
	}
	return contractDegradationCloseCountSql
}

// The providers' contracts closed in the window from the close set, through its
// destination index: the same contracts, ids and close times. The set holds no
// size, so the provider list reads each contract's by one primary-key scan for
// each group of ids, as it reads their reports, and the other statements by the
// contract's own key.
var providerStatsTransferBytesSideSql = contractHotCloseRewrite(contractHotCloseRewrite(providerStatsTransferBytesSQL, `
		SELECT contract.contract_id, contract.destination_id, contract.transfer_byte_count
		FROM `+providerStatsProviderArraySql+`
		CROSS JOIN LATERAL (
			SELECT contract_id, destination_id, transfer_byte_count
			FROM transfer_contract
			WHERE destination_id = ANY(provider.destination_ids) AND close_time >= $2`, `
		SELECT contract.contract_id, contract.destination_id
		FROM `+providerStatsProviderArraySql+`
		CROSS JOIN LATERAL (
			SELECT contract_id, destination_id
			FROM contract_close_set
			WHERE destination_id = ANY(provider.destination_ids) AND close_time >= $2`), `
	)
	SELECT eligible.destination_id, COALESCE(SUM(`+contractCountedByteCountSql("report.used_transfer_byte_count", "eligible.transfer_byte_count")+`), 0)
	FROM report`, `
	), size AS MATERIALIZED (
		SELECT held.contract_id, held.transfer_byte_count
		FROM id_range
		CROSS JOIN LATERAL (
			SELECT contract_id, transfer_byte_count
			FROM transfer_contract
			WHERE contract_id = ANY(id_range.contract_ids)
				AND contract_id BETWEEN id_range.first_contract_id AND id_range.last_contract_id
			OFFSET 0
		) held
	)
	SELECT eligible.destination_id, COALESCE(SUM(`+contractCountedByteCountSql("report.used_transfer_byte_count", "size.transfer_byte_count")+`), 0)
	FROM report
	JOIN size ON size.contract_id = report.contract_id`)

var providerStatsOverviewTransferBytesSideSql = contractHotCloseRewrite(contractHotCloseRewrite(providerStatsOverviewTransferBytesSQL, `
		SELECT contract_id, close_time, transfer_byte_count
		FROM transfer_contract
		WHERE destination_id = ANY(provider.destination_ids) AND close_time >= $2`, `
		SELECT contract_id, close_time
		FROM contract_close_set
		WHERE destination_id = ANY(provider.destination_ids) AND close_time >= $2`),
	"contract.transfer_byte_count", contractSizeSql("cc.contract_id"))

var providerStatsClientTransferBytesSideSql = contractHotCloseRewrite(contractHotCloseRewrite(providerStatsClientTransferBytesSql, `
			FROM transfer_contract tc`, `
			FROM contract_close_set tc`),
	"tc.transfer_byte_count", contractSizeSql("cc.contract_id"))

// A provider's closed contracts per served client from the close set, each
// read by its primary key for its client.
var providerStatsClientDetailsSideSql = contractHotCloseRewrite(providerStatsClientDetailsSql, `
			FROM transfer_contract tc
			INNER JOIN contract_close cc ON
				cc.contract_id = tc.contract_id AND cc.party = 'destination'
			WHERE tc.destination_id = $1 AND tc.close_time >= $2 AND tc.source_id <> '00000000-0000-0000-0000-000000000000'::uuid`, `
			FROM contract_close_set side
			CROSS JOIN LATERAL (
				SELECT contract_id, source_id, close_time, transfer_byte_count FROM transfer_contract
				WHERE transfer_contract.contract_id = side.contract_id AND
					(destination_id = $1 AND close_time >= $2 AND source_id <> '00000000-0000-0000-0000-000000000000'::uuid) IS TRUE
				OFFSET 0
			) tc
			INNER JOIN contract_close cc ON
				cc.contract_id = tc.contract_id AND cc.party = 'destination'
			WHERE side.destination_id = $1 AND side.close_time >= $2`)

// The provider stats' close-time statements for a window from windowStart.
type providerStatsCloseStatements struct {
	transferBytes         string
	overviewTransferBytes string
	clientTransferBytes   string
	clientDetails         string
}

func providerStatsCloseStatementsFor(ctx context.Context, windowStart time.Time) providerStatsCloseStatements {
	if contractHotCloseReads.closeSetCovers(ctx, windowStart) {
		return providerStatsCloseStatements{
			transferBytes:         providerStatsTransferBytesSideSql,
			overviewTransferBytes: providerStatsOverviewTransferBytesSideSql,
			clientTransferBytes:   providerStatsClientTransferBytesSideSql,
			clientDetails:         providerStatsClientDetailsSideSql,
		}
	}
	return providerStatsCloseStatements{
		transferBytes:         providerStatsTransferBytesSQL,
		overviewTransferBytes: providerStatsOverviewTransferBytesSQL,
		clientTransferBytes:   providerStatsClientTransferBytesSql,
		clientDetails:         providerStatsClientDetailsSql,
	}
}
