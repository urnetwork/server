// What a client's row keeps of its connections (owner, 2026-12-10;
// model/network_client_connection_address.go). A connection's row is deleted
// as the connection closes, and a client that does not provide leaves no
// address data on the server, so the client's row keeps the little that
// outlives its connections, overwritten, never a history:
//
//   - network_client.price_tier: for a device (a top-level client), the name
//     of the pro.yml price tier its latest connection's address resolved to,
//     never the country, which a purchase's price tier reads in place of the
//     countries the network's devices connected from
//     (controller/price_tier_signals.go). NULL is unknown: a device that has
//     not connected since this release, or whose latest address had no
//     country, which a purchase reads as no signal.
//   - network_client.has_connected: whether the client ever connected, which
//     the monitors read where they used to look for a closed connection row
//     (probe cleanup, identity churn). NULL is not yet known: a client that
//     has not connected since this release.
//
// Both columns are nullable with no default, so PostgreSQL adds them in the
// catalog: no row is rewritten, and every row already stored reads NULL. They
// are added only when absent, under a two-second lock bound: network_client
// takes every auth and many connects, which queue behind the ALTER's lock
// while it waits, so the wait is kept short, and a failed wait is safe to
// retry. Nothing is dropped and no other column changes: the release running
// when it applies names every column it reads and writes, so it runs beside
// them and leaves them NULL.
//
// Deploy order: the release builder applies this on Main before it rolls the
// services. A connect service of the new release writes the columns, and its
// connections leave no row once they close; one of the old release still
// writes the address facts of every client and marks its rows closed until it
// is replaced, and the reaper deletes every closed row at its next run.
//
// A later release, once no service of a release before this one runs, drops
// network_client_connection.client_address_port, which nothing reads and this
// release no longer writes (SET LOCAL lock_timeout = '2s'; ALTER TABLE
// network_client_connection DROP COLUMN IF EXISTS client_address_port). With no
// writer left to mark a row closed, the same release can retire the readers of
// closed rows (the reaper's batch, the location pass's recently closed read,
// the closed-row index network_client_connection_closed_disconnect_time), then
// drop disconnect_time.
package server

// The migration's statement.
const networkClientConnectFactsSchemaSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE network_client
		ADD COLUMN IF NOT EXISTS price_tier varchar(32) NULL,
		ADD COLUMN IF NOT EXISTS has_connected bool NULL;
`

var networkClientConnectFactsSchemaMigration = newSqlMigration(networkClientConnectFactsSchemaSql)

// The version of the migration that adds the columns in this binary, found by
// its SQL, so a test follows the migration to whatever position a merge gives
// it. Zero when the binary lacks it.
func NetworkClientConnectFactsSchemaVersion() int {
	for index, migration := range migrations {
		if sql, ok := migration.(*SqlMigration); ok && sql.sql == networkClientConnectFactsSchemaSql {
			return index + 1
		}
	}
	return 0
}
