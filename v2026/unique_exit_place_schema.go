// Where a device's unique exit is drawn keeps no place of its caller (owner,
// 2026-12-10: a client that does not provide keeps no location; model
// client_unique_exit_model.go). Until 2026-12-11 a device that asked best
// available had it kept as the country best-available discovery drew its
// caller from first: a single country location_id in
// proxy_unique_exit.specs_json, the same as a device that picked that
// country. The release after keeps best available as itself, and a row it
// did not write is rewritten by model.ReplaceKeptExitCountries, which takes
// only a country that says more than the row's exit does (owner decision 27,
// 2026-12-11): a device row whose live exit is in the country it kept is left
// as it is, and any other, whose live exit is in another country or names
// none, or which has no live exit, becomes plain best available. A device
// sends its destination again with every connect, so its next set restores a
// pick, as the rows cannot be told apart.
//
//   - specs_in_exit_country: the row's place is its exit's country, which its
//     live assignment keeps (a provider's place), until the device's next set
//     rewrites the row. The first version of the rewrite set it on a row that
//     kept a single country, which became best available placed by its live
//     exit's country (owner decision 25); the rewrite sets it on no row now,
//     and the readers still read a row so marked by its exit's country.
//
// The column is NOT NULL with a constant default, so PostgreSQL adds it in the
// catalog without rewriting the table, under a two-second lock bound, safe to
// retry. The rewrite does not run here: a service of the release before reads
// best available as its caller's country or the US, so it would move a
// rewritten row's exit elsewhere. `bringyourctl db replace-kept-places` runs
// it after the deploy.
package server

import (
	"context"
)

// The migration's column.
const uniqueExitPlaceColumnsSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE proxy_unique_exit
		ADD COLUMN IF NOT EXISTS specs_in_exit_country bool NOT NULL DEFAULT false;
`

const uniqueExitPlaceMigrationId = "20261211_unique_exit_place"

var uniqueExitPlaceMigration = newSchemaCodeMigration(uniqueExitPlaceMigrationId, uniqueExitPlaceColumnsSql, migration_20261211_UniqueExitPlace)

// Adds the column. The rows are rewritten after the deploy
// (model.ReplaceKeptExitCountries).
func migration_20261211_UniqueExitPlace(ctx context.Context) {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, uniqueExitPlaceColumnsSql))
	})
}

// The version of the migration in this binary, found by its id, so a test
// follows it to whatever position a merge gives it. Zero when the binary
// lacks it.
func UniqueExitPlaceSchemaVersion() int {
	return CodeMigrationVersion(uniqueExitPlaceMigrationId)
}
