package server

// The address a password reset code was sent to, kept while the code lives
// (model/auth_code_resend.go; owner 2026-12-12). A request for a reset code
// to the same address while the user's code lives sends that code again; a
// request for another address gets a new code, which voids it. Codes were
// stored per user only, and a reset code resets the account whichever of its
// addresses it went to, so nothing said where one had gone.
//
// The address is kept as the keyed hash its code budgets are recorded under
// (model userAuthCodeSendBudgetId: the password pepper over the normalized
// email or phone), never the email or phone itself, and only while the code
// lives: a code that is used or replaced loses it then, and the hourly
// account expiry clears it from a code past its timeout, reading the codes
// that keep one through the partial index (owner 2026-12-10: keep nothing
// longer than needed).
//
// One nullable uuid column, without a default, and one partial index that no
// row matches until the release that sets the column runs, created only when
// absent under a two-second lock bound. Nothing is rewritten, and the index
// build reads a table of a week of reset codes. The running release neither
// reads nor writes the column: its codes, and every code issued before, keep
// no address and are replaced on the next request, as every code was before.
const userAuthResetAddressSchemaSql = `
	SET LOCAL lock_timeout = '2s';
	ALTER TABLE user_auth_reset ADD COLUMN IF NOT EXISTS user_auth_hash uuid NULL;
	CREATE INDEX IF NOT EXISTS user_auth_reset_user_auth_hash_time
	ON user_auth_reset (reset_time)
	WHERE user_auth_hash IS NOT NULL;
`

// The position of the migration, for its tests and the monitor's contract.
func UserAuthResetAddressSchemaMigrationVersion() int {
	return sqlMigrationVersion(userAuthResetAddressSchemaSql)
}
