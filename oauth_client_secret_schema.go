package server

// Confidential oauth clients (oauth/client.go, oauth/client_auth.go): a
// client registered with token_endpoint_auth_method client_secret_basic or
// client_secret_post has a secret, kept only as its sha-256 hash. A client
// without one is public and must use pkce.
//
// One nullable column on a small table, added only when absent under a
// five-second lock bound. Nothing is rewritten, and the running release never
// reads it, so every client registered before it stays public.
const oauthClientSecretSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE oauth_client
		ADD COLUMN IF NOT EXISTS client_secret_hash bytea NULL;
`

func OauthClientSecretSchemaMigrationVersion() int {
	return sqlMigrationVersion(oauthClientSecretSchemaSql)
}
