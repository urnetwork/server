package server

// One-click unsubscribe (controller/email_unsubscribe.go): an address that
// stopped a stream of account email that has no state of its own. The address
// is kept only as the SHA-256 of its normalized form, so the table names no one
// and a send checks its recipient by the same digest. One row per address and
// stream. The row is an opt-out, so it stays when an account is deleted: the
// address asked never to get the stream again. The account that signs in with
// the address removes it from Settings to get the stream back
// (controller/epoch_earnings_email_setting.go).
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const emailUnsubscribeSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS email_unsubscribe (
		user_auth_hash bytea NOT NULL,
		stream varchar(32) NOT NULL,
		unsubscribe_time timestamp NOT NULL,
		PRIMARY KEY (user_auth_hash, stream)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func EmailUnsubscribeSchemaMigrationVersion() int {
	return sqlMigrationVersion(emailUnsubscribeSchemaSql)
}
