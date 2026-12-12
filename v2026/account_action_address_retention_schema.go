// The attempts of the account action budgets keyed by a hash of the caller's
// address are removed once past the window they are counted in (owner,
// 2026-12-10; model/account_action_address_retention.go), an hour for the
// extender activation's and a day for the card purchase starts', where the
// other actions' attempts are kept two days. The sweep reads those attempts by
// time through this partial index, which holds only them: without it, it would
// read every action's attempts of the last two days to find them.
//
// The index is built CONCURRENTLY, as the account actions write the table on
// request paths. An interrupted build leaves an invalid index, which the
// migration's rerun drops before it builds again. Nothing else changes, and
// the release running when it applies neither reads nor needs it.
//
// The actions are written as literals, so the planner proves the index covers
// the sweep's reads; an address-keyed action added later needs its own
// migration that rebuilds the index with it (a model test checks that every
// such action is covered).
package server

const accountActionAddressIndexRecoverySql = `
	DROP INDEX CONCURRENTLY IF EXISTS network_user_action_attempt_address_time
`

const accountActionAddressIndexSql = `
	CREATE INDEX CONCURRENTLY network_user_action_attempt_address_time
	ON network_user_action_attempt (create_time)
	WHERE action IN (
		'extender_activate_address_v4',
		'extender_activate_address_v6',
		'extender_activate_proven_address_v4',
		'extender_activate_proven_address_v6',
		'stripe_trial_start_address',
		'stripe_purchase_start_address'
	)
`

const accountActionAddressIndexAuditSql = `
	DROP INDEX IF EXISTS network_user_action_attempt_address_time;
	CREATE INDEX network_user_action_attempt_address_time
	ON network_user_action_attempt (create_time)
	WHERE action IN (
		'extender_activate_address_v4',
		'extender_activate_address_v6',
		'extender_activate_proven_address_v4',
		'extender_activate_proven_address_v6',
		'stripe_trial_start_address',
		'stripe_purchase_start_address'
	)
`

var accountActionAddressIndexMigration = newRestartableOnlineSqlMigration(
	accountActionAddressIndexRecoverySql,
	accountActionAddressIndexSql,
	accountActionAddressIndexAuditSql,
)

// The version of the migration that builds the index in this binary, found by
// its SQL, so the monitor and the tests follow it to whatever position a merge
// gives it. Zero when the binary lacks it.
func AccountActionAddressIndexMigrationVersion() int {
	for index, migration := range migrations {
		if online, ok := migration.(*OnlineSqlMigration); ok && online.sql == accountActionAddressIndexSql {
			return index + 1
		}
	}
	return 0
}
