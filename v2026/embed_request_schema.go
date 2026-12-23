package server

// Self-serve Embed (owner decisions 2026-12-08: "Anyone can request, we
// approve", and accepting the Embed terms is a visit to ur.io/embed; model
// network_embed_request_model.go, EMBED1.md §7). Two new tables:
//
//   - embed_request: a network's one request for an Embed starter pack as it
//     filled it in (editable while pending), and the owner's decision with
//     the offer an approval stores. The owner's list reads it by status and
//     request time.
//   - embed_terms_acceptance: each acceptance of the Embed terms, with the
//     version, the SHA-256 of the exact markdown served and who accepted it.
//     A record: never updated. Its client_ip held the caller's address until
//     embed_terms_acceptance_address_schema.go cleared it and made it hold
//     nothing.
//
// Both go with their network (model/network_deletion_cleanup.go). New tables
// only, under a five-second lock bound. The running release never reads them.
const embedRequestSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS embed_request (
		network_id uuid NOT NULL,
		user_id uuid NOT NULL,
		app_name varchar(128) NOT NULL,
		website varchar(256) NOT NULL,
		use_case varchar(4000) NOT NULL,
		expected_monthly_users bigint NOT NULL,
		expected_monthly_byte_count bigint NOT NULL,
		request_time timestamp NOT NULL,
		update_time timestamp NOT NULL,
		status varchar(16) NOT NULL,
		decision_time timestamp NULL,
		offer_client_limit int NULL,
		offer_monthly_byte_count bigint NULL,
		offer_months int NULL,
		offer_terms_version varchar(16) NULL,
		accept_time timestamp NULL,
		PRIMARY KEY (network_id)
	);
	CREATE INDEX IF NOT EXISTS embed_request_status_request_time
		ON embed_request (status, request_time);
	CREATE TABLE IF NOT EXISTS embed_terms_acceptance (
		acceptance_id uuid NOT NULL,
		network_id uuid NOT NULL,
		user_id uuid NOT NULL,
		terms_version varchar(16) NOT NULL,
		terms_sha256 char(64) NOT NULL,
		accept_time timestamp NOT NULL,
		client_ip varchar(64) NOT NULL DEFAULT '',
		PRIMARY KEY (acceptance_id)
	);
	CREATE INDEX IF NOT EXISTS embed_terms_acceptance_network_accept_time
		ON embed_terms_acceptance (network_id, accept_time);
`

// The position of the migration, for its tests and the monitor's contract.
func EmbedRequestSchemaMigrationVersion() int {
	return sqlMigrationVersion(embedRequestSchemaSql)
}
