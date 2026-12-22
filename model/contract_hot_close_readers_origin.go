// The companion origin and pair readers' statements from the open set
// (contract_hot_close.go; docs/HOT-CONTRACT-CLOSE.md, phase 2). An origin read
// has two arms: the pair's open contracts, through the unresolved pair partial
// indexes the close blocks HOT on, and its lingering ones, through
// contract_origin_linger (contract_origin_linger.go), which no close index
// serves. Only the open arm moves: to the pair index of contract_open_set,
// which holds the same undisputed open contracts with the columns the read
// needs. A read that also needs a contract's networks takes the side table's
// ids, in the arm's order and limit, and reads each contract by its primary
// key with the arm's condition as one test outside every index condition.
//
// The side statements come from the lingering statements, so an origin read
// uses them only while both side tables are complete, and its previous
// statement while either is not.
package model

import (
	"context"
)

// The condition of an unexpired contract's id on the open set, as one test
// outside every index condition: the open set is not partitioned, so the bound
// prunes nothing there, and as a range of its primary key it would hold most
// of the table.
var openSetUnexpiredContractIdBoundSql = `(` + unexpiredContractIdBoundSql("contract_id") + `) IS TRUE`

var companionOriginExistsSideSql = contractHotCloseRewrite(companionOriginExistsSql, `
		SELECT 1 FROM transfer_contract
		WHERE
			-- equivalent to the generated open flag but opaque to legacy
			-- false-zero open/outcome indexes
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			-- ids lead with their creation millisecond: an unexpired
			-- contract's id is at least this bound
			`+unexpiredContractIdBoundSql("contract_id")+` AND`, `
		SELECT 1 FROM contract_open_set
		WHERE
			NOT dispute AND
			`+openSetUnexpiredContractIdBoundSql+` AND`)

var companionPlainOriginSideSql = contractHotCloseRewrite(contractHotCloseRewrite(companionPlainOriginSql, `
                            SELECT transfer_byte_count FROM transfer_contract
                            WHERE
                                (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                `+unexpiredContractIdBoundSql("contract_id")+` AND`, `
                            SELECT transfer_byte_count FROM contract_open_set
                            WHERE
                                NOT dispute AND
                                `+openSetUnexpiredContractIdBoundSql+` AND`), `
                        FROM transfer_contract
                        WHERE
							-- The CASE is equivalent to the generated open flag but
							-- opaque to legacy false-zero open/outcome indexes.
							(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                            -- ids lead with their creation millisecond: an
                            -- unexpired contract's id is at least this bound
                            `+unexpiredContractIdBoundSql("contract_id")+` AND`, `
                        FROM contract_open_set
                        WHERE
                            NOT dispute AND
                            `+openSetUnexpiredContractIdBoundSql+` AND`)

// The open chained origins of the pair ($1, $2) from the open set, the
// earliest limit of them (all when limit is empty), each read by its primary
// key for its networks with the arm's condition. The lookup repeats the
// contract id bound outside the test: its days prune the plan to the
// partitions that hold unexpired contracts.
func companionChainedOpenOriginSideSql(limit string) string {
	return `(
                                SELECT contract.*
                                FROM (
                                    SELECT contract_id FROM contract_open_set
                                    WHERE
                                        NOT dispute AND
                                        ` + openSetUnexpiredContractIdBoundSql + ` AND
                                        COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                        source_id = $1 AND
                                        destination_id = $2 AND
                                        companion_contract_id IS NOT NULL
                                    ORDER BY create_time ASC` + limit + `
                                    OFFSET 0
                                ) AS side
                                CROSS JOIN LATERAL (
                                    SELECT contract_id, create_time, transfer_byte_count,
                                        payer_network_id, source_network_id, destination_network_id
                                    FROM transfer_contract
                                    WHERE
                                        transfer_contract.contract_id = side.contract_id AND
                                        ` + unexpiredContractIdBoundSql("transfer_contract.contract_id") + ` AND
                                        (
                                            (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                            COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                            source_id = $1 AND
                                            destination_id = $2 AND
                                            companion_contract_id IS NOT NULL
                                        ) IS TRUE
                                    OFFSET 0
                                ) AS contract
                            ) AS open_companion_origin`
}

const companionEarliestSideLimitSql = `
                                    LIMIT 1`

var companionChainedOriginSideSql = contractHotCloseRewrite(contractHotCloseRewrite(companionChainedOriginSql, `
                                FROM transfer_contract
                                WHERE
                                    (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                    `+unexpiredContractIdBoundSql("contract_id")+` AND
                                    COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                    source_id = $1 AND destination_id = $2 AND
                                    companion_contract_id IS NOT NULL
                                UNION ALL`, `
                                FROM `+companionChainedOpenOriginSideSql("")+`
                                UNION ALL`), `
                            FROM transfer_contract
                            WHERE
								-- Keep both generic open and outcome-null partial
								-- indexes ineligible for this pair lookup.
								(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
                                -- ids lead with their creation millisecond: an
                                -- unexpired contract's id is at least this bound
                                `+unexpiredContractIdBoundSql("contract_id")+` AND
                                COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
                                source_id = $1 AND
                                destination_id = $2 AND
                                companion_contract_id IS NOT NULL
                            ORDER BY create_time ASC
                            LIMIT 1`, `
                            FROM `+companionChainedOpenOriginSideSql(companionEarliestSideLimitSql)+`
                            ORDER BY create_time ASC
                            LIMIT 1`)

var zeroEscrowPlainOriginSideSql = contractHotCloseRewrite(zeroEscrowPlainOriginSql, `
			FROM transfer_contract
			WHERE
				-- equivalent to the generated open flag but opaque to legacy
				-- false-zero open/outcome indexes
				(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
				-- ids lead with their creation millisecond: an unexpired
				-- contract's id is at least this bound
				`+unexpiredContractIdBoundSql("contract_id")+` AND`, `
			FROM contract_open_set
			WHERE
				NOT dispute AND
				`+openSetUnexpiredContractIdBoundSql+` AND`)

var zeroEscrowChainedOriginSideSql = contractHotCloseRewrite(zeroEscrowChainedOriginSql, `
			FROM transfer_contract
			WHERE
				-- equivalent to the generated open flag but opaque to legacy
				-- false-zero open/outcome indexes
				(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
				-- ids lead with their creation millisecond: an unexpired
				-- contract's id is at least this bound
				`+unexpiredContractIdBoundSql("contract_id")+` AND
				COALESCE(expiration_time, create_time + interval '60 minutes') > statement_timestamp() AT TIME ZONE 'UTC' AND
				source_id = $1 AND
				destination_id = $2 AND
				companion_contract_id IS NOT NULL
			ORDER BY create_time ASC
			LIMIT 1`, `
			FROM `+companionChainedOpenOriginSideSql(companionEarliestSideLimitSql)+`
			ORDER BY create_time ASC
			LIMIT 1`)

// The statements of one origin read or selection: every one from the same
// side tables.
type companionOriginStatements struct {
	exists        string
	plainOrigin   string
	chainedOrigin string

	zeroEscrowPlainOrigin   string
	zeroEscrowChainedOrigin string
}

var (
	// the closed arms from the closed pair range of
	// transfer_contract_open_source_id, before the lingering origins' side
	// table is complete
	companionOriginLegacyStatements = &companionOriginStatements{
		exists:                  legacyCompanionOriginExistsSql,
		plainOrigin:             legacyCompanionPlainOriginSql,
		chainedOrigin:           legacyCompanionChainedOriginSql,
		zeroEscrowPlainOrigin:   legacyZeroEscrowPlainOriginSql,
		zeroEscrowChainedOrigin: legacyZeroEscrowChainedOriginSql,
	}
	// the closed arms from contract_origin_linger
	companionOriginLingerStatements = &companionOriginStatements{
		exists:                  companionOriginExistsSql,
		plainOrigin:             companionPlainOriginSql,
		chainedOrigin:           companionChainedOriginSql,
		zeroEscrowPlainOrigin:   zeroEscrowPlainOriginSql,
		zeroEscrowChainedOrigin: zeroEscrowChainedOriginSql,
	}
	// the open arms from contract_open_set too
	companionOriginOpenSetStatements = &companionOriginStatements{
		exists:                  companionOriginExistsSideSql,
		plainOrigin:             companionPlainOriginSideSql,
		chainedOrigin:           companionChainedOriginSideSql,
		zeroEscrowPlainOrigin:   zeroEscrowPlainOriginSideSql,
		zeroEscrowChainedOrigin: zeroEscrowChainedOriginSideSql,
	}
)

// The origin statements for this read. Call it before acquiring the connection
// the read runs on: either state may be read on a connection of its own. A read
// that keeps the closed pair range counts as a legacy read of the open set too.
func companionOriginStatementsFor(ctx context.Context) *companionOriginStatements {
	if !contractOriginLingerReads.ready(ctx) {
		contractHotCloseCount(contractHotCloseSideOpen, false)
		return companionOriginLegacyStatements
	}
	if contractHotCloseReads.openSetReady(ctx) {
		return companionOriginOpenSetStatements
	}
	return companionOriginLingerStatements
}

// The pair's reusable escrows from the open set. Everything but the contract's
// openness is read as before: its closes and its escrow by its id, each inside
// the contract id bound.
var openTransferEscrowsSideSql = contractHotCloseRewrite(contractHotCloseRewrite(openTransferEscrowsSql, `
                FROM transfer_contract
`, `
                FROM contract_open_set AS transfer_contract
`), `
					-- This is equivalent to the generated-open expression but
					-- remains opaque to false-zero legacy partial indexes.
					(CASE WHEN transfer_contract.outcome IS NULL THEN transfer_contract.dispute = false ELSE false END) AND
                    -- ids lead with their creation millisecond: an unexpired
                    -- contract's id is at least this bound
                    `+unexpiredContractIdBoundSql("transfer_contract.contract_id")+` AND`, `
                    NOT transfer_contract.dispute AND
                    (`+unexpiredContractIdBoundSql("transfer_contract.contract_id")+`) IS TRUE AND`)

func openTransferEscrowsStatement(ctx context.Context) string {
	if contractHotCloseReads.openSetReady(ctx) {
		return openTransferEscrowsSideSql
	}
	return openTransferEscrowsSql
}
