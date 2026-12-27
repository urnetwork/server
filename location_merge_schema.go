package server

// The location ids of the rows that the location de-duplication merged away,
// each with the row it was merged into (model/location_deduplicate_model.go,
// model/location_merge_model.go). A device keeps the ids of the places its user
// picked, and the server the places of hosted proxies, unique exits and agent
// keys, so an id is asked for long after its row is gone: until this table it
// then named no place, and a connect there found no provider.
//
// location_id is one of the columns a later merge repoints (locationReferences),
// so an id always leads to a row that exists in one step. merged_id is not named
// for a location id: that would make it such a column too.
//
// A new table only, under a five-second lock bound. The rows merged before it
// are not in it. The running release never names it, but its taskworker refuses
// to start a de-duplication while the schema has a location column it does not
// know, so none starts between the migration and the taskworker that ships with
// it. One that is under way at the migration goes on, and its merges are not
// recorded: apply the migration while none runs ("[loc]deduplicated" in the log
// is the end of one). A service that runs before the migration answers as the
// running release does (model hasLocationMerges).
const locationMergeSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS location_merge (
		merged_id uuid NOT NULL,
		location_id uuid NOT NULL,
		merge_time timestamp NOT NULL,
		PRIMARY KEY (merged_id)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func LocationMergeSchemaMigrationVersion() int {
	return sqlMigrationVersion(locationMergeSchemaSql)
}
