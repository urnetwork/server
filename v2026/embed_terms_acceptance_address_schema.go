package server

// The Embed terms acceptance keeps no address (owner, 2026-10-13: the server
// never stores user IPs; 2026-12-16: "No traffic logs"). An acceptance kept the
// caller's raw IP in client_ip until its network was deleted. The release that
// applies after this migration writes none; this migration clears every
// address already stored and makes the column hold nothing from now on,
// whatever a writer sends: a trigger empties it on every insert and on every
// update of it, so the release still running while this applies, which writes
// the address, stores none either.
//
// The column stays, empty, so the running release's insert still succeeds.
// Dropping it, and with it the trigger, is a later cleanup once no running
// release writes it (CODESTYLE "Database migrations and deploy order").
//
// The update reads a table of one row per Embed acceptance, which the owner
// approves one by one, under a five-second lock bound.
const embedTermsAcceptanceAddressSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE OR REPLACE FUNCTION embed_terms_acceptance_no_address()
	RETURNS trigger LANGUAGE plpgsql AS $no_address$` + EmbedTermsAcceptanceNoAddressBodySql + `$no_address$;
	DROP TRIGGER IF EXISTS embed_terms_acceptance_no_address ON embed_terms_acceptance;
	CREATE TRIGGER embed_terms_acceptance_no_address
	BEFORE INSERT OR UPDATE OF client_ip ON embed_terms_acceptance
	FOR EACH ROW EXECUTE FUNCTION embed_terms_acceptance_no_address();
	UPDATE embed_terms_acceptance SET client_ip = '' WHERE client_ip <> '';
`

// The trigger function's body, shared with the monitor's contract so an
// altered function cannot hide behind an unchanged migration head.
const EmbedTermsAcceptanceNoAddressBodySql = `
BEGIN
	NEW.client_ip := '';
	RETURN NEW;
END
`

// The position of the migration, for its tests and the monitor's contract.
func EmbedTermsAcceptanceAddressMigrationVersion() int {
	return sqlMigrationVersion(embedTermsAcceptanceAddressSchemaSql)
}
