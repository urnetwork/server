package server

// The schema of the mobile carrier filter (model/provider_carrier_model.go).
// Both migrations are additive and apply before or after the deploy: the
// running release never reads what they add.

// The carrier facts the egress ingest stores beside the class of the address
// its key was taken from (provider_egress_location.egress_class): the address's
// autonomous system and organization, as GeoLite2 ASN names them, and the ARIN
// database's mark that its route is originated only by mobile networks. They
// share the class's observed time (egress_class_observed_at); the address
// itself is still never stored. The vendor-era asn, org and mobile columns
// beside them are a retired prober's and stay unwritten.
//
// Columns with constant defaults are a catalog change that rewrites no row.
// While ADD COLUMN waits for its ACCESS EXCLUSIVE lock, new readers of the
// table (find-providers, the reliability reads, the ingest) queue behind it,
// so the lock timeout bounds that wait: a busy table makes the migration give
// up, and a rerun applies it.
const providerCarrierEgressColumnsSql = `
    SET LOCAL lock_timeout = '2s';
    ALTER TABLE provider_egress_location
        ADD COLUMN IF NOT EXISTS egress_asn bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS egress_asn_org varchar(256) NOT NULL DEFAULT '',
        ADD COLUMN IF NOT EXISTS egress_mobile bool NOT NULL DEFAULT false
`

// The listing's read (providerCarrierRowsSql) walks the mobile rows only, by
// their observed time. Built online: CREATE INDEX CONCURRENTLY takes no lock
// that blocks the table's reads or writes, and the recovery statement drops
// the invalid index an interrupted build leaves, so a rerun builds it again.
var providerCarrierEgressMobileIndexMigration = newRestartableOnlineSqlMigration(
	`DROP INDEX CONCURRENTLY IF EXISTS provider_egress_location_egress_mobile`,
	`CREATE INDEX CONCURRENTLY provider_egress_location_egress_mobile
		 ON provider_egress_location (egress_class_observed_at)
		 WHERE egress_mobile`,
	`DROP INDEX IF EXISTS provider_egress_location_egress_mobile;
		 CREATE INDEX provider_egress_location_egress_mobile
		 ON provider_egress_location (egress_class_observed_at)
		 WHERE egress_mobile`,
)

// The versions of the carrier filter's migrations, each its position in the
// migration list, for the monitor's schema contracts
// (monitor/migration_provider_carrier.go). Zero for one the list lacks.
type ProviderCarrierMigrationVersions struct {
	EgressColumns     int
	EgressMobileIndex int
}

func ProviderCarrierMigrationVersion() ProviderCarrierMigrationVersions {
	versions := ProviderCarrierMigrationVersions{
		EgressColumns: sqlMigrationVersion(providerCarrierEgressColumnsSql),
	}
	for index, migration := range migrations {
		if migration == providerCarrierEgressMobileIndexMigration {
			versions.EgressMobileIndex = index + 1
		}
	}
	return versions
}
