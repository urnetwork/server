package server

// The Google Play purchases moved from an account that is gone to the account
// their owner restores them from (model/play_purchase_move_model.go), as
// apple_subscription_move keeps the App Store's. One new table keyed by the
// purchase token, and the accounts that deleted_network lacks: those deleted before
// it whose only record is a Play renewal, found as DeletedNetworkBackfillSql found
// the App Store's.
//
// Nothing existing is locked beyond a read or rewritten: the backfill reads the
// renewals once. A running release reads neither. Apply before
// deploying the api and the taskworker that read the table.
const playPurchaseMoveSchemaSql = `
		CREATE TABLE play_purchase_move (
			purchase_token text NOT NULL,
			from_network_id uuid NOT NULL,
			to_network_id uuid NOT NULL,
			credited_expiry_time timestamp NULL,
			move_time timestamp NOT NULL,

			PRIMARY KEY (purchase_token)
		);
	` + PlayDeletedNetworkBackfillSql

// The migration's second step: every network that a Play renewal names and whose row
// is gone, recorded once with source backfill. Exported for its database test
// (model/deleted_network_model_db_test.go).
const PlayDeletedNetworkBackfillSql = `
		INSERT INTO deleted_network (network_id, delete_time, source)
		SELECT DISTINCT renewal.network_id, now() AT TIME ZONE 'utc', 'backfill'
		FROM subscription_renewal renewal
		WHERE renewal.market = 'google'
		  AND renewal.network_id <> '00000000-0000-0000-0000-000000000000'
		  AND NOT EXISTS (
			SELECT 1 FROM network WHERE network.network_id = renewal.network_id
		  )
		ON CONFLICT (network_id) DO NOTHING
	`

// The position of the migration, for its tests and the monitor's contract.
func PlayPurchaseMoveSchemaMigrationVersion() int {
	return sqlMigrationVersion(playPurchaseMoveSchemaSql)
}
