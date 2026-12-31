// Which tables hold contracts, so that a backup can write them into a file of
// their own.
//
// The database answers, so a new table counts from its first day. A table holds contracts when it has a column that names one
// (contract_id, or a name that ends in it), or is listed here because it names
// a contract's parties by another key. Each table counts once: a partitioned
// one by its parent, since its partitions follow it, and a partition that was
// detached by itself. A table PostgreSQL does not log is in no backup at all,
// so it is not listed.
//
// TestBackupContractTablesCoverTheSchema refuses a table that could hold
// contracts and is neither found by the rule nor reviewed.
package server

import "strings"

// Tables that name contracts or their parties without a column for a
// contract's id: contract_participant holds the clients of a contract's stream,
// by stream; a provider's work cut and the window built from the cuts list
// contracts inside a signed original.
var backupContractPartyTables = []string{
	"contract_participant",
	"provider_work_cut",
	"provider_work_window",
}

// A new view: nothing existing is locked or read, and no release reads it but
// the backup.
var backupContractTableSchemaSql = `
	CREATE VIEW backup_contract_table AS
	SELECT
		namespace.nspname::text AS schema_name,
		relation.relname::text AS table_name
	FROM pg_class AS relation
	INNER JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
	WHERE
		relation.relkind IN ('r', 'p') AND
		NOT relation.relispartition AND
		relation.relpersistence = 'p' AND
		namespace.nspname <> 'information_schema' AND
		namespace.nspname NOT LIKE 'pg\_%' AND
		(
			EXISTS (
				SELECT 1 FROM pg_attribute AS field
				WHERE
					field.attrelid = relation.oid AND
					0 < field.attnum AND
					NOT field.attisdropped AND
					field.attname ~ '(^|_)contract_ids?$'
			) OR
			relation.relname IN ('` + strings.Join(backupContractPartyTables, "', '") + `')
		);
`

// The position of the migration, for its tests and the monitor's contract.
func BackupContractTableSchemaMigrationVersion() int {
	return sqlMigrationVersion(backupContractTableSchemaSql)
}
