// An x402 settle transaction buys once (controller/x402_controller.go,
// x402SettleTransactionUseInTx): the Pro month's renewal row keyed by the
// transaction alone, whichever network it was granted to. The grant reads its
// transaction's renewals through this partial index, which holds only x402
// renewals, under the transaction's lock; the index's uniqueness keeps a
// second network's renewal of one transaction out even from a build that
// still keyed the grant on the network and the transaction. An x402 renewal
// with no transaction (a settlement the facilitator answered without one) is
// left out, as the grant keys nothing on it.
//
// Built CONCURRENTLY, as every renewal and grant writes the table on request
// paths. The build fails on transactions already granted to more than one
// network, so Main's x402 renewals are read for duplicates before it is
// applied; an interrupted or failed build leaves an invalid index, which the
// migration's rerun drops before it builds again. Nothing else changes, and
// the release running when it applies only gains the index's reads.
package server

const x402SettleTransactionIndexRecoverySql = `
	DROP INDEX CONCURRENTLY IF EXISTS subscription_renewal_x402_transaction
`

const x402SettleTransactionIndexSql = `
	CREATE UNIQUE INDEX CONCURRENTLY subscription_renewal_x402_transaction
	ON subscription_renewal (transaction_id)
	WHERE market = 'x402' AND transaction_id <> ''
`

const x402SettleTransactionIndexAuditSql = `
	DROP INDEX IF EXISTS subscription_renewal_x402_transaction;
	CREATE UNIQUE INDEX subscription_renewal_x402_transaction
	ON subscription_renewal (transaction_id)
	WHERE market = 'x402' AND transaction_id <> ''
`

var x402SettleTransactionIndexMigration = newRestartableOnlineSqlMigration(
	x402SettleTransactionIndexRecoverySql,
	x402SettleTransactionIndexSql,
	x402SettleTransactionIndexAuditSql,
)

// The version of the migration that builds the index in this binary, found by
// its SQL, so the monitor and the tests follow it to whatever position a merge
// gives it. Zero when the binary lacks it.
func X402SettleTransactionIndexMigrationVersion() int {
	for index, migration := range migrations {
		if online, ok := migration.(*OnlineSqlMigration); ok && online.sql == x402SettleTransactionIndexSql {
			return index + 1
		}
	}
	return 0
}
