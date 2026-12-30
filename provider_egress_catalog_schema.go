package server

// The last destination catalog that loaded (qualityprobe.yml,
// model/provider_egress_catalog_model.go). A deployment whose file is missing or
// refused serves this one instead of stopping every URL measurement
// (controller/provider_egress_catalog_last_good.go).
//
// One row, whose key admits no second. content is the file's text as it was
// read, so the parser that reads the file reads it too, and config_version is
// the config release it came with, which orders two releases that are live at
// once.
//
// A new table only, under a five-second lock bound. The running release never
// names it. Apply before deploying the api and the taskworker that keep the
// catalog; one that runs before it serves its file as before, and has nothing to
// fall back to.
const providerEgressCatalogSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS provider_egress_catalog (
		singleton boolean NOT NULL DEFAULT true,
		config_version varchar(128) NOT NULL,
		content text NOT NULL,
		store_time timestamp NOT NULL,
		PRIMARY KEY (singleton),
		CONSTRAINT provider_egress_catalog_singleton CHECK (singleton)
	);
`

// The position of the migration, for its tests and the monitor's contract.
func ProviderEgressCatalogSchemaMigrationVersion() int {
	return sqlMigrationVersion(providerEgressCatalogSchemaSql)
}
