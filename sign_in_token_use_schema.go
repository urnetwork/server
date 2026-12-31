package server

// What the identity tokens of the sign-in providers were used for
// (model/sign_in_token_use.go): one row for each token that was shown, until it
// has expired. A row holds hashes only, and names no person: the token's, the
// one of the secret the token first came with, and the one of the request or the
// account that used it.
//
// A new table and its index only, under a five-second lock bound: nothing
// existing is locked, read or rewritten, and the running release never names the
// table. Apply before deploying the api and the taskworker that ship with it: a
// sign-in with a provider writes it, and is refused while it can't.
const signInTokenUseSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS sign_in_token_use (
		token_hash bytea NOT NULL,
		secret_hash bytea NULL,
		expire_time timestamp NOT NULL,
		use_kind varchar(16) NULL,
		use_by_hash bytea NULL,
		checked bool NOT NULL DEFAULT false,
		check_by_hash bytea NULL,
		PRIMARY KEY (token_hash)
	);
	CREATE INDEX IF NOT EXISTS sign_in_token_use_expire_time ON sign_in_token_use (expire_time);
`

// The position of the migration, for its tests and the monitor's contract.
func SignInTokenUseSchemaMigrationVersion() int {
	return sqlMigrationVersion(signInTokenUseSchemaSql)
}
