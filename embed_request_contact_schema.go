package server

// The country and contact email of a self-serve Embed request (model
// network_embed_request_model.go, EMBED1.md §7): a request names the country
// its requester is based in, without which it can't be approved, and an email
// address for a question about it. Both are kept on the request and on the
// requests it replaced, and go with the network.
//
// Two columns on each of the two tables with a constant default, so a catalog
// change only, under a five-second lock bound. An empty value is a request
// made before the fields. The running release names its columns and never
// reads or writes these. Apply before deploying the api, the taskworker and
// bringyourctl that do.
const embedRequestContactSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE embed_request
		ADD COLUMN IF NOT EXISTS country_code varchar(2) NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS contact_email varchar(254) NOT NULL DEFAULT '';
	ALTER TABLE embed_request_history
		ADD COLUMN IF NOT EXISTS country_code varchar(2) NOT NULL DEFAULT '',
		ADD COLUMN IF NOT EXISTS contact_email varchar(254) NOT NULL DEFAULT '';
`

// The position of the migration, for its tests and the monitor's contract.
func EmbedRequestContactSchemaMigrationVersion() int {
	return sqlMigrationVersion(embedRequestContactSchemaSql)
}
