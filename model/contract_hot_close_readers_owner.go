// The open set's readers by one endpoint or one payer, and the scans of every
// unresolved contract (contract_hot_close.go; docs/HOT-CONTRACT-CLOSE.md, phase
// 2): the removed client's open contracts, the probe shard payer's unresolved
// ones, the summary and the digest of a payer's due contracts, the startup
// closure scan and the operator's synchronous closure scan. Each needs only the
// side table's columns, so each reads the side table alone.
package model

import (
	"context"
)

// The removed client's open contracts from the open set, each arm through the
// pair index that leads with its endpoint.
var removedClientOpenContractsSideSql = contractHotCloseRewrite(contractHotCloseRewrite(removedClientOpenContractsSql, `
		SELECT contract_id, destination_id
		FROM transfer_contract
		WHERE
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			`+unexpiredContractIdBoundSql("contract_id")+` AND`, `
		SELECT contract_id, destination_id
		FROM contract_open_set
		WHERE
			NOT dispute AND
			`+openSetUnexpiredContractIdBoundSql+` AND`), `
		SELECT contract_id, source_id
		FROM transfer_contract
		WHERE
			(CASE WHEN outcome IS NULL THEN dispute = false ELSE false END) AND
			`+unexpiredContractIdBoundSql("contract_id")+` AND`, `
		SELECT contract_id, source_id
		FROM contract_open_set
		WHERE
			NOT dispute AND
			`+openSetUnexpiredContractIdBoundSql+` AND`)

func removedClientOpenContractsStatement(ctx context.Context) string {
	if contractHotCloseReads.openSetReady(ctx) {
		return removedClientOpenContractsSideSql
	}
	return removedClientOpenContractsSql
}

// The contracts of one shard payer that have no outcome from the open set:
// every row of the payer, disputed or not, through its payer index. The set
// holds only contracts without an outcome.
const proberShardPayerContractScopeSideSql = `
	CROSS JOIN LATERAL (
		SELECT contract_id, NULL::varchar AS outcome
		FROM contract_open_set
		WHERE payer_network_id = payer_scope.network_id
		OFFSET 0
	) AS scoped_contract
`

var (
	proberShardReportedContractsSideSql      = contractHotCloseRewrite(proberShardReportedContractsSql, proberShardPayerContractScopeSql, proberShardPayerContractScopeSideSql)
	proberShardHasUnresolvedContractsSideSql = contractHotCloseRewrite(proberShardHasUnresolvedContractsSql, proberShardPayerContractScopeSql, proberShardPayerContractScopeSideSql)
)

// The probe shard's contract statements for its next read or transaction.
type proberShardContractStatements struct {
	reported      string
	hasUnresolved string
}

// Call it before acquiring the connection, or starting the transaction, the
// statements run in.
func proberShardContractStatementsFor(ctx context.Context) proberShardContractStatements {
	if contractHotCloseReads.openSetReady(ctx) {
		return proberShardContractStatements{
			reported:      proberShardReportedContractsSideSql,
			hasUnresolved: proberShardHasUnresolvedContractsSideSql,
		}
	}
	return proberShardContractStatements{
		reported:      proberShardReportedContractsSql,
		hasUnresolved: proberShardHasUnresolvedContractsSql,
	}
}

// The payer's due set from the open set alone, as openTransferByteCountSideSql
// reads its open bytes.
var (
	payerDueContractsSummarySideSql = contractHotCloseRewrite(payerDueContractsSummarySql,
		payerDueContractSetLegacyFromSql, payerDueContractSetSideFromSql)
	payerDueContractsDigestSideSql = contractHotCloseRewrite(payerDueContractsDigestSql,
		payerDueContractSetLegacyFromSql, payerDueContractSetSideFromSql)
)

const payerDueContractSetLegacyFromSql = `
				FROM transfer_contract
				WHERE payer_network_id=$1 AND (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)`

const payerDueContractSetSideFromSql = `
				FROM contract_open_set
				WHERE payer_network_id=$1 AND NOT dispute`

// The summary's and the digest's statements for this read.
func payerDueContractSetStatements(ctx context.Context) (summary string, digest string) {
	if contractHotCloseReads.openSetReady(ctx) {
		return payerDueContractsSummarySideSql, payerDueContractsDigestSideSql
	}
	return payerDueContractsSummarySql, payerDueContractsDigestSql
}

// A page of the startup closure scan (work.ScheduleOpenContractClosures): the
// unresolved contracts after $2 in contract id order, at most $1 of them.
const unresolvedContractExpirationPageSql = `SELECT contract_id,expiration_time FROM transfer_contract
				WHERE outcome IS NULL AND contract_id>$2 ORDER BY contract_id LIMIT $1`

// Both scans walk transfer_contract_outcome_null in contract id order; from the
// open set they walk its primary key.
var (
	unresolvedContractExpirationPageSideSql = contractHotCloseRewrite(unresolvedContractExpirationPageSql, `FROM transfer_contract
				WHERE outcome IS NULL AND contract_id>$2`, `FROM contract_open_set
				WHERE contract_id>$2`)
	synchronousContractClosurePageSideSql = contractHotCloseRewrite(synchronousContractClosurePageSql, `FROM transfer_contract
					WHERE outcome IS NULL AND contract_id>$1`, `FROM contract_open_set
					WHERE contract_id>$1`)
)

// The startup closure scan's statement for its next page. Call it before
// acquiring the page's connection.
func UnresolvedContractExpirationPageStatement(ctx context.Context) string {
	if contractHotCloseReads.openSetReady(ctx) {
		return unresolvedContractExpirationPageSideSql
	}
	return unresolvedContractExpirationPageSql
}

func synchronousContractClosurePageStatement(ctx context.Context) string {
	if contractHotCloseReads.openSetReady(ctx) {
		return synchronousContractClosurePageSideSql
	}
	return synchronousContractClosurePageSql
}
