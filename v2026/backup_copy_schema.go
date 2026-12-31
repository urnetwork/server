// What a backup can take out of a copy of the database before it writes a file:
// the rows outside the contracts that say which provider somebody uses.
//
// The database only names the statements: backup_copy_statements returns them
// as text, in order, and changes nothing wherever it runs. They are for an
// instance started on a copy, with triggers and foreign keys off, as one
// transaction.
//
// TestBackupTablesNamingAUserAndAProviderAreReviewed refuses a new table with
// columns for both that neither the contracts' rule nor a statement here covers.
package server

import "fmt"

// The statements, by their order.
var backupCopyStatements = []string{
	// A report that a provider does not work counts for minutes and is deleted
	// after a day (model.ProviderClientVerdictRetentionSettings).
	`DELETE FROM provider_client_verdict`,
}

// A function that only returns text: nothing existing is locked or read, and
// no release reads it but the backup.
var backupCopySchemaSql = `
	CREATE FUNCTION backup_copy_statements()
	RETURNS TABLE (statement_order integer, statement text)
	LANGUAGE sql STABLE AS $backup_copy_statements$
		SELECT listed.place::integer, listed.statement
		FROM unnest(ARRAY[` + backupStatementTextsSql(backupCopyStatements) + `]) WITH ORDINALITY AS listed(statement, place)
		ORDER BY listed.place
	$backup_copy_statements$;
`

// The statements as text literals, a tag of their own around each.
func backupStatementTextsSql(statements []string) (texts string) {
	for i, statement := range statements {
		if i != 0 {
			texts += ", "
		}
		texts += fmt.Sprintf(`$statement$%s$statement$`, statement)
	}
	return
}

// The position of the migration, for its tests and the monitor's contract.
func BackupCopySchemaMigrationVersion() int {
	return sqlMigrationVersion(backupCopySchemaSql)
}
