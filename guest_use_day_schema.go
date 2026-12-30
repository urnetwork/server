package server

// The day on which a guest account with a store plan was last used, which the restore of
// the plan from another account reads (model/unreachable_guest_model.go). One new table
// with one row per account, overwritten in place: it keeps no time, place or device, and
// no earlier day.
//
// An account has a row for as long as it has the plan and no sign-in. The taskworker
// adds and removes the rows (model.KeepGuestUseDays), and the api and connect change
// their day (session/guest_use_day.go).
//
// Nothing existing is locked or rewritten. A running release does not read the table.
// Apply before deploying the services that use it.
const guestUseDaySchemaSql = `
		CREATE TABLE guest_use_day (
			network_id uuid NOT NULL,
			use_day date NOT NULL,

			PRIMARY KEY (network_id)
		)
	`

// The position of the migration, for its tests and the monitor's contract.
func GuestUseDaySchemaMigrationVersion() int {
	return sqlMigrationVersion(guestUseDaySchemaSql)
}
