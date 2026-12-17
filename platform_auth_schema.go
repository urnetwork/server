package server

// The post-quantum server keys of the platform's fronts (G2; platformauth,
// model/platform_auth_model.go, connect PLATFORM-AUTH.md): one row per key the
// issuer made, kept as the issue log. A row holds the key's certificate, its
// seed sealed under the vault's wrapping secret for its host, and who issued
// it, when and whether the daily schedule did. The fronts read their host's
// newest key in date; the watch reads the issues of the last two days.
//
// A new table and its two indexes only, under a five-second lock bound. The
// running release never reads it.
const platformAuthServerKeySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS platform_auth_server_key (
		certificate_hash bytea NOT NULL,
		host varchar(128) NOT NULL,
		purpose smallint NOT NULL,
		issuer_key_id bytea NOT NULL,
		not_before timestamp NOT NULL,
		not_after timestamp NOT NULL,
		issue_time timestamp NOT NULL,
		issuer_host varchar(128) NOT NULL,
		schedule varchar(16) NOT NULL,
		certificate bytea NOT NULL,
		wrapped_seed bytea NOT NULL,
		PRIMARY KEY (certificate_hash)
	);
	CREATE INDEX IF NOT EXISTS platform_auth_server_key_host_not_after ON platform_auth_server_key (host, not_after);
	CREATE INDEX IF NOT EXISTS platform_auth_server_key_issue_time ON platform_auth_server_key (issue_time);
`

// The position of the migration, for its tests.
func PlatformAuthServerKeySchemaMigrationVersion() int {
	return sqlMigrationVersion(platformAuthServerKeySchemaSql)
}
