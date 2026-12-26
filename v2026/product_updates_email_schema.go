package server

// The product-updates email (owner 2026-11-30; model/product_updates_email.go,
// controller/product_updates_email_controller.go): a network that signs in
// with a seed phrase, a wallet or as a guest has no address for its product
// updates, so the account Settings tick asks for one. Each time the tick is
// turned on with an address, a row records the address with its consent
// evidence (the time, the exact consent text version, the app's platform,
// version and language, where it was turned on, and the country of the
// request's address). Each confirmation email carries a new token, stored
// only as its SHA-256, so only the latest link works.
// The campaigns mail the address only once its confirmation link was used
// (confirm_time, double opt-in) and until the row ends: a newer consent, the
// tick turned off, an unsubscribe, or the network's removal (which deletes
// the rows). An ended row stays as the record of what was agreed and when.
//
//   - at most one live row per network (the partial unique index);
//   - the token's hash finds the row from the confirmation link;
//   - lower(email) finds the rows of an address, for an unsubscribe and for
//     the confirmation emails' per-address limit.
//
// A new table only, under a five-second lock bound. The running release
// never reads it.
const productUpdatesEmailSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS network_product_updates_email (
		consent_id uuid NOT NULL,
		network_id uuid NOT NULL,
		email varchar(256) NOT NULL,
		consent_time timestamp NOT NULL,
		consent_text_version varchar(64) NOT NULL,
		consent_platform varchar(16) NOT NULL DEFAULT '',
		consent_app_version varchar(64) NOT NULL DEFAULT '',
		consent_locale varchar(32) NOT NULL DEFAULT '',
		consent_surface varchar(16) NOT NULL DEFAULT '',
		consent_ip_country varchar(2) NOT NULL DEFAULT '',
		confirm_token_hash bytea NULL,
		confirm_sent_time timestamp NULL,
		confirm_send_count int NOT NULL DEFAULT 0,
		confirm_time timestamp NULL,
		end_time timestamp NULL,
		end_reason varchar(32) NOT NULL DEFAULT '',
		PRIMARY KEY (consent_id)
	);
	CREATE UNIQUE INDEX IF NOT EXISTS network_product_updates_email_live
		ON network_product_updates_email (network_id) WHERE end_time IS NULL;
	CREATE INDEX IF NOT EXISTS network_product_updates_email_network_consent_time
		ON network_product_updates_email (network_id, consent_time);
	CREATE UNIQUE INDEX IF NOT EXISTS network_product_updates_email_confirm_token
		ON network_product_updates_email (confirm_token_hash);
	CREATE INDEX IF NOT EXISTS network_product_updates_email_lower_email
		ON network_product_updates_email (lower(email));
`

// The position of the migration, for its tests.
func ProductUpdatesEmailSchemaMigrationVersion() int {
	return sqlMigrationVersion(productUpdatesEmailSchemaSql)
}
