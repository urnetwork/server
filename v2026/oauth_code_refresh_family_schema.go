package server

// The refresh family an authorization code's exchange issued (oauth/code.go,
// oauth/code_replay.go). A code presented again that proves its pkce verifier,
// or its confidential client's secret, but is not an exact resend of the
// exchange that redeemed it, revokes that family: rfc 6749 4.1.2 asks that the
// tokens issued from a code used twice be revoked. NULL for a code whose
// exchange issued no refresh token, and for one redeemed before this column.
//
// One nullable column, without a default, on a table of short-lived rows (a
// code lives a minute, and the reaper removes it once expired), added only
// when absent under a five-second lock bound. Nothing is rewritten, and the
// running release neither reads nor writes it: a code it redeems records no
// family, and that code's reuse revokes nothing, as before.
const oauthCodeRefreshFamilySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE oauth_authorization_code
		ADD COLUMN IF NOT EXISTS refresh_family_id uuid NULL;
`

func OauthCodeRefreshFamilySchemaMigrationVersion() int {
	return sqlMigrationVersion(oauthCodeRefreshFamilySchemaSql)
}
