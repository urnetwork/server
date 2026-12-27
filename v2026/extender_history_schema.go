// What the extender directory keeps of where an extender was, matched to what
// reads it (owner 2026-12-12, "Match the readers";
// model/network_extender_history_retention.go):
//
//   - network_extender.accuracy_km is the radius of the lookup that placed the
//     extender's latest activation, beside the place that activation wrote on
//     the same row. The derive phase reads an extender's genesis there
//     (model.GetNetworkExtenderGeneses), no longer from the activation history.
//   - an activation's history row keeps its country only: from this release an
//     activation writes no address hash and no city, region or radius, and the
//     hourly extender sweep clears them from the rows written before, once the
//     release before may no longer run (ReleaseBeforeMayRun), or `bringyourctl
//     db replace-kept-places` does at once after the deploy.
//
// The column is nullable with no default, so PostgreSQL adds it in the catalog
// without rewriting network_extender, under a two-second lock bound, safe to
// retry. The migration then fills it for each extender from the radius its
// latest activation stored, in one statement over the directory, which holds a
// row per identity key ever activated. An extender the release before
// activates after the migration has none until its next activation, within a
// day, and the derive phase anchors it with the default radius until then.
//
// A later release, once no service of a release before this one runs, drops
// network_extender_activation's emptied client_address_hash, location_id,
// city_location_id, region_location_id and accuracy_km, and their entries in
// the location deduplication (model/location_deduplicate_model.go).
package server

import (
	"context"
)

// The migration's column.
const extenderHistorySql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE network_extender ADD COLUMN IF NOT EXISTS accuracy_km real NULL;
`

// The radius of each extender's latest activation, for the extenders with
// none yet. A rerun sets only rows still null.
const extenderHistoryAccuracySql = `
	SET LOCAL lock_timeout = '2s';
	UPDATE network_extender
	SET accuracy_km = latest.accuracy_km
	FROM (
		SELECT DISTINCT ON (extender_id) extender_id, accuracy_km
		FROM network_extender_activation
		ORDER BY extender_id, activate_time DESC, activation_id
	) AS latest
	WHERE
		latest.extender_id = network_extender.extender_id AND
		network_extender.accuracy_km IS NULL AND
		latest.accuracy_km IS NOT NULL;
`

const extenderHistoryMigrationId = "20261212_extender_history"

// The schema audit replays the column's DDL in the callback's place.
var extenderHistoryMigration = newSchemaCodeMigration(extenderHistoryMigrationId, extenderHistorySql, migration_20261212_ExtenderHistory)

// Adds the column, then fills it in its own transaction, so the alter's lock
// is held only for the alter.
func migration_20261212_ExtenderHistory(ctx context.Context) {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, extenderHistorySql))
	})
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, extenderHistoryAccuracySql))
	})
}

// The version of the migration in this binary, found by its id, so the sweep
// and the tests follow it to whatever position a merge gives it. Zero when the
// binary lacks it.
func ExtenderHistorySchemaVersion() int {
	return CodeMigrationVersion(extenderHistoryMigrationId)
}
