package server

// The history of self-serve Embed requests (owner 2026-12-08, "Yes, after
// 30 days": a declined network may request again once the cooldown ends;
// model/network_embed_request_model.go, EMBED1.md §7). A new request replaces
// the network's embed_request row, and the request it replaces is kept here
// as it stood, with the decision and the offer, and the time it was
// replaced. A record: never updated. It goes with its network
// (model/network_deletion_cleanup.go).
//
// A new table only, under a five-second lock bound. The running release
// never reads it.
const embedRequestHistorySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS embed_request_history (
		history_id uuid NOT NULL,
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
		archive_time timestamp NOT NULL,
		PRIMARY KEY (history_id)
	);
	CREATE INDEX IF NOT EXISTS embed_request_history_network_request_time
		ON embed_request_history (network_id, request_time);
`

// The position of the migration, for its tests and the monitor's contract.
func EmbedRequestHistorySchemaMigrationVersion() int {
	return sqlMigrationVersion(embedRequestHistorySchemaSql)
}
