// How a backup's contracts file becomes one of destination-only contracts:
// provider, bytes and times, and no sender in any form.
//
// Once a close takes the user out of its contract (model/contract_unlink.go),
// the contracts that still name one are those that were open at the moment of
// the backup's copy, and the few whose close had to keep a name. The backup
// takes them out of its private copy of the database before it writes the
// contracts file (backup_contract_table_schema.go), so that file says of no
// contract who used it.
//
// The database only names the statements: backup_contract_user_statements
// returns them as text, in order, and changes nothing wherever it runs. The
// backup runs them, on the instance it started on its own copy, with triggers
// and foreign keys off, as one transaction.
//
// What they leave behind, for a database restored from the files:
//   - an open contract without its user's side, its payer and its reservations.
//     Its deadline has passed; it is settled without that part, and its
//     traffic counts as unfunded;
//   - no return list and no debit that was not yet applied, both of the
//     seconds before the copy: the balances stay as they stand;
//   - no contract that has traffic and neither a name nor an answer for the
//     weekly settlement, since one such contract holds a whole week back;
//   - no contract between devices of one network, open or closed: its provider
//     is its user. A share on one's own network credits no provider.
//
// Contracts created before the unlink was turned on (unlink_at_close_time) are
// not looked at: their closes kept the names, for as long as the contracts
// live. So the file holds destination-only contracts, and is called that, only
// once none of them is left: backup_contracts_destination_only answers that for
// the copy, after the statements ran. While the unlink is off there is no
// statement at all, and the answer is no.
package server

import "fmt"

const backupContractUserZeroId = `'00000000-0000-0000-0000-000000000000'::uuid`

// Whether an end of the contract in row is its user: the usage origin's end,
// and both when both are of one network or the direction is an old one that
// does not say.
func backupContractUserEndSql(row string, source bool) string {
	provider := row + `.usage_origin_is_source IS TRUE`
	if source {
		provider = row + `.usage_origin_is_source IS FALSE`
	}
	return `(NOT (` + provider + `) OR ` + row + `.source_network_id = ` + row + `.destination_network_id)`
}

// The assignments that take the user out of transfer_contract, whose payer
// becomes payer.
func backupContractUserAssignmentsSql(payer string) string {
	source, destination := backupContractUserEndSql("transfer_contract", true), backupContractUserEndSql("transfer_contract", false)
	return `
		source_id = CASE WHEN ` + source + ` THEN ` + backupContractUserZeroId + ` ELSE source_id END,
		source_network_id = CASE WHEN ` + source + ` THEN ` + backupContractUserZeroId + ` ELSE source_network_id END,
		destination_id = CASE WHEN ` + destination + ` THEN ` + backupContractUserZeroId + ` ELSE destination_id END,
		destination_network_id = CASE WHEN ` + destination + ` THEN ` + backupContractUserZeroId + ` ELSE destination_network_id END,
		payer_network_id = ` + payer
}

// Whether the contract in row still names its user or its payer.
func backupContractUserNamedSql(row string) string {
	return `(
			` + backupContractUserEndSql(row, true) + ` AND (` + row + `.source_id <> ` + backupContractUserZeroId + ` OR ` + row + `.source_network_id <> ` + backupContractUserZeroId + `) OR
			` + backupContractUserEndSql(row, false) + ` AND (` + row + `.destination_id <> ` + backupContractUserZeroId + ` OR ` + row + `.destination_network_id <> ` + backupContractUserZeroId + `) OR
			` + row + `.payer_network_id <> ` + backupContractUserZeroId + `
		)`
}

// Whether the closed contract in row has a share of a provider in its user's own
// network.
func backupContractOwnSharesSql(row string) string {
	return fmt.Sprintf(`COALESCE(%s.usage_answer >> %d <> 0, false)`, row, ContractUsageAnswerSharesBit)
}

// The statements, by their order. %1$L is the first contract id looked at: one
// minted a while after the unlink was turned on, when every process follows the
// switch and no older report of it is left.
var backupContractUserStatements = []string{
	// the reservations first, while the contracts still say which are open
	`DELETE FROM transfer_escrow USING transfer_contract
		WHERE transfer_contract.outcome IS NULL AND transfer_escrow.contract_id = transfer_contract.contract_id`,
	`DELETE FROM transfer_escrow WHERE contract_id >= %1$L`,
	`DELETE FROM transfer_debit_journal`,
	`DELETE FROM contract_origin_linger`,
	// What a close had to leave named, and what is removed whole. Its own
	// table, because PostgreSQL reads with several workers for one but not for
	// an update.
	`CREATE TEMPORARY TABLE backup_contract_named AS
		SELECT
			closed.contract_id,
			closed.usage_answer IS NULL AND ` + ProviderUsageArchiveKeepsSql("closed") + ` OR ` + backupContractOwnSharesSql("closed") + ` AS removed
		FROM transfer_contract AS closed
		WHERE closed.contract_id >= %1$L AND closed.outcome IS NOT NULL AND
			(` + backupContractOwnSharesSql("closed") + ` OR ` + backupContractUserNamedSql("closed") + `)
		UNION ALL
		SELECT open_contract.contract_id, true
		FROM transfer_contract AS open_contract
		WHERE open_contract.outcome IS NULL AND
			` + backupContractUserEndSql("open_contract", true) + ` AND ` + backupContractUserEndSql("open_contract", false),
	`DELETE FROM contract_close_report USING backup_contract_named AS named
		WHERE named.removed AND contract_close_report.contract_id = named.contract_id`,
	`DELETE FROM transfer_contract USING backup_contract_named AS named
		WHERE named.removed AND transfer_contract.contract_id = named.contract_id`,
	`UPDATE transfer_contract SET` + backupContractUserAssignmentsSql(`CASE WHEN payer_network_id IS NOT NULL THEN `+backupContractUserZeroId+` END`) + `
		FROM backup_contract_named AS named
		WHERE transfer_contract.contract_id = named.contract_id`,
	// open, or in dispute: nobody pays for it any more
	`UPDATE transfer_contract SET` + backupContractUserAssignmentsSql("NULL") + `
		WHERE outcome IS NULL`,
}

// The first contract id minted five minutes after the unlink was turned on, ten
// times what a process takes to follow the switch; no row while it is off.
const backupContractUserFirstIdSql = `
	SELECT (lpad(to_hex((extract(epoch FROM cut.unlink_at_close_time + interval '5 minutes') * 1000)::bigint), 12, '0') || repeat('0', 20))::uuid AS first_contract_id
	FROM contract_user_cut AS cut
	WHERE cut.singleton_id = 1 AND cut.unlink_at_close AND cut.unlink_at_close_time IS NOT NULL`

// A table of the contracts file that can name a sender, and which of its rows
// do, once the statements ran.
type backupContractSenderRows struct {
	table     string
	condition string
}

// In the first three the rows of later contracts name the provider alone: the
// unlink and the side records see to it. Of the others no row may be there.
var backupContractSenders = []backupContractSenderRows{
	{"transfer_contract", "contract_id < unlinked.first_contract_id"},
	{"transfer_escrow_sweep", "contract_id < unlinked.first_contract_id"},
	{"contract_close_report_evidence", "contract_id < unlinked.first_contract_id"},
	{"transfer_escrow", "true"},
	{"transfer_debit_journal", "true"},
	{"contract_origin_linger", "true"},
	{"contract_open_set", "true"},
	{"legacy_settlement_intent", "true"},
	{"audit_contract_event", "true"},
}

func backupContractSendersSql() (conditions string) {
	for _, rows := range backupContractSenders {
		conditions += ` AND
			NOT EXISTS (SELECT 1 FROM ` + rows.table + ` WHERE ` + rows.condition + `)`
	}
	return
}

// The unlink's switch and since when it has been on without a break: nullable
// columns, a constant-time change of a table with one row, whose other columns
// alone a release before this one reads. And two functions: one that only
// returns text, and one that reads whether a sender is left.
var backupContractUserSchemaSql = `
	ALTER TABLE contract_user_cut
		ADD COLUMN unlink_at_close boolean NULL,
		ADD COLUMN unlink_at_close_time timestamp NULL;
	CREATE FUNCTION backup_contract_user_statements()
	RETURNS TABLE (statement_order integer, statement text)
	LANGUAGE sql STABLE AS $backup_contract_user_statements$
		SELECT
			listed.place::integer,
			format(listed.template, unlinked.first_contract_id)
		FROM (` + backupContractUserFirstIdSql + `) AS unlinked
		CROSS JOIN LATERAL unnest(ARRAY[` + backupStatementTextsSql(backupContractUserStatements) + `]) WITH ORDINALITY AS listed(template, place)
		ORDER BY listed.place
	$backup_contract_user_statements$;
	CREATE FUNCTION backup_contracts_destination_only()
	RETURNS boolean
	LANGUAGE sql STABLE AS $backup_contracts_destination_only$
		SELECT EXISTS (
			SELECT 1 FROM (` + backupContractUserFirstIdSql + `) AS unlinked
			WHERE true` + backupContractSendersSql() + `
		)
	$backup_contracts_destination_only$;
`

// The position of the migration, for its tests and the monitor's contract.
func BackupContractUserSchemaMigrationVersion() int {
	return sqlMigrationVersion(backupContractUserSchemaSql)
}
