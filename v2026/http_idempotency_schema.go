package server

// The durable records of idempotency keys (router/idempotency.go,
// router/idempotency_store.go): the money routes' keyed requests, one row
// per caller, route and key. The row names neither: record_key is a keyed
// digest of the scope and the key under a server pepper, and value is the
// claim (a fingerprint, a token and the claim's end) or the answer, sealed
// with a secret derived from the key and the pepper. A row lives until
// expire_time: an answer's day (a refusal's ten minutes), and a claim's row
// as long as an answer's would, so a claim whose holder ended without an
// answer answers its repeats "outcome unknown" instead of letting them run
// again. It is then removed by the taskworker's retention
// (model.RemoveExpiredHttpIdempotencyRecords), through the expiry index.
//
// A new table only, under a five-second lock bound. The running release never
// reads it.
const httpIdempotencySchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS http_idempotency_record (
		record_key bytea NOT NULL,
		value bytea NOT NULL,
		create_time timestamp NOT NULL,
		expire_time timestamp NOT NULL,
		PRIMARY KEY (record_key)
	);
	CREATE INDEX IF NOT EXISTS http_idempotency_record_expire_time
		ON http_idempotency_record (expire_time);
`

// The position of the migration, for its tests and the monitor's contract.
func HttpIdempotencySchemaMigrationVersion() int {
	return sqlMigrationVersion(httpIdempotencySchemaSql)
}
