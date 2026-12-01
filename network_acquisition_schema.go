// Where a sign-up came from, as its own client reported it
// (model/network_acquisition_model.go, controller/network_acquisition.go):
// one row per network, written once by the network create that made it. The
// fields are an allowlist of coarse, first-party values the server normalizes
// itself: the channel (ur.io or a Play install), the five utm_* values, the
// referring site's host and the path of the first ur.io page. Nothing here
// identifies a visitor or a device: no click id, cookie, address or user
// agent. The row goes with its network (model/network_deletion_cleanup.go).
//
// The migration only creates the table, empty: no existing table is locked or
// rewritten. The five-second lock bound keeps a catalog wait from stalling
// behind a long reader, and a table that exists already is left as it is, so
// a failed lock wait is safe to retry. The running release never reads or
// writes it, so it applies before the deploy of the api that writes it.
package server

// The migration's statement. The column widths are the normalized values'
// bounds (model/network_acquisition_model.go).
const networkAcquisitionSchemaSql = `
	DO $network_acquisition$
	BEGIN
		PERFORM set_config('lock_timeout', '5s', true);
		IF to_regclass('public.network_acquisition') IS NULL THEN
			CREATE TABLE network_acquisition (
				network_id uuid NOT NULL,
				channel varchar(16) NOT NULL DEFAULT '',
				utm_source varchar(64) NOT NULL DEFAULT '',
				utm_medium varchar(64) NOT NULL DEFAULT '',
				utm_campaign varchar(64) NOT NULL DEFAULT '',
				utm_content varchar(64) NOT NULL DEFAULT '',
				utm_term varchar(64) NOT NULL DEFAULT '',
				referrer_host varchar(128) NOT NULL DEFAULT '',
				landing_path varchar(128) NOT NULL DEFAULT '',
				create_time timestamp NOT NULL,
				PRIMARY KEY (network_id)
			);
		END IF;
	END
	$network_acquisition$
`

var networkAcquisitionMigration = newSqlMigration(networkAcquisitionSchemaSql)

// The version of the migration that creates the table in this binary, found
// by its SQL, so the monitor's contract follows the migration to whatever
// position a merge gives it. Zero when the binary lacks it.
func NetworkAcquisitionMigrationVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == networkAcquisitionSchemaSql {
			return index + 1
		}
	}
	return 0
}
