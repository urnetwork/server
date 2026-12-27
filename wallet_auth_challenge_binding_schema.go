package server

// A wallet challenge records what it was issued for (model
// wallet_auth_challenge_model.go): purpose is NULL for a sign-in challenge and
// names the purpose otherwise, and network_id is the authenticated network a
// purpose challenge was issued to. A challenge is used only for the purpose
// and, for a purpose challenge, only by the network it records.
//
// Two nullable columns on a table whose rows live five minutes, added only when
// absent under a five-second lock bound: nothing is rewritten, and every row
// already there is a sign-in challenge, as it was issued. The release that
// ships with this writes and reads both columns on every challenge, so binaries
// require it (db_runtime_migration_test.go). The running release names neither
// column, and its sign-ins keep working while this applies.
const walletAuthChallengeBindingSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE wallet_auth_challenge
		ADD COLUMN IF NOT EXISTS purpose varchar(32) NULL,
		ADD COLUMN IF NOT EXISTS network_id uuid NULL;
`

// The position of the migration, for its tests and the monitor's contract.
func WalletAuthChallengeBindingMigrationVersion() int {
	return sqlMigrationVersion(walletAuthChallengeBindingSchemaSql)
}
