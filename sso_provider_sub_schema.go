package server

// SSO sign-ins keyed by the provider's subject (model/auth_sso_subject.go):
// network_user_auth_sso gains provider_sub, the provider's stable id of the
// account (the `sub` of a Google or Apple identity token, an X account's id).
// A row added from a verified token keeps it, and a row from before records
// the subject of its next sign-in. A sign-in whose email has the provider's
// row with another subject is refused, so an email the provider gives to
// another account no longer signs in to the account that used it. A partial
// index on (auth_type, provider_sub) finds the account whose email changed at
// the provider.
//
// One nullable column with no default, added only when absent, which
// PostgreSQL keeps in the catalog: no row is rewritten. The index is partial
// over rows no release before this one writes (a subject), created only when
// absent; everything runs under a five-second lock bound, so a failed lock wait
// is safe to retry.
//
// Deploy order: apply this before the api that reads and writes the column. A
// release before it names the columns it reads and writes, so it neither sees
// nor needs it, and keeps running during the deploy: a row an older api adds
// has no subject, and records one at its next sign-in on the new api.
const ssoProviderSubSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE network_user_auth_sso
		ADD COLUMN IF NOT EXISTS provider_sub varchar(256) NULL;
	CREATE INDEX IF NOT EXISTS network_user_auth_sso_provider_sub
		ON network_user_auth_sso (auth_type, provider_sub)
		WHERE provider_sub IS NOT NULL;
`

func SsoProviderSubSchemaMigrationVersion() int {
	return sqlMigrationVersion(ssoProviderSubSchemaSql)
}
