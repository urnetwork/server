// The Embed monthly data grant (model/network_embed_grant_model.go, EMBED1.md
// §6): one row per network on an Embed plan with a monthly data allowance.
// The row holds the allowance (the bytes each UTC calendar month, from its
// start to its end) and the month it last granted, with that grant's balance.
// The hourly sweep grants each month once, and a month already granted is
// never granted again. The row goes with its network
// (model/network_deletion_cleanup.go).
//
// The migration only creates the table, empty: no existing table is locked or
// rewritten. The five-second lock bound keeps a catalog wait from stalling
// behind a long reader, and a table that exists already is left as it is, so
// a failed lock wait is safe to retry. The running release never reads or
// writes it, so it applies before the deploy of the taskworker and the
// bringyourctl that use it.
package server

// The migration's statement.
const networkEmbedGrantSchemaSql = `
	DO $network_embed_grant$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		IF to_regclass('public.network_embed_grant') IS NULL THEN
			CREATE TABLE network_embed_grant (
				network_id uuid NOT NULL,
				monthly_byte_count bigint NOT NULL,
				start_time timestamp NOT NULL,
				end_time timestamp NOT NULL,
				cycle_start_time timestamp NULL,
				balance_id uuid NULL,
				create_time timestamp NOT NULL,
				update_time timestamp NOT NULL,
				PRIMARY KEY (network_id)
			);
		END IF;
	END
	$network_embed_grant$
`

var networkEmbedGrantMigration = newSqlMigration(networkEmbedGrantSchemaSql)

// The version of the migration that creates the table in this binary, found
// by its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func NetworkEmbedGrantSchemaMigrationVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == networkEmbedGrantSchemaSql {
			return index + 1
		}
	}
	return 0
}
