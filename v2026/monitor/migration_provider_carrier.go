// The mobile carrier filter's schema (server db_provider_carrier_schema.go,
// model/provider_carrier_model.go) belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server/v2026"

// Two additive migrations, each versioned by its position in the migration
// list, so the contracts follow them wherever a merge places them: the
// carrier facts' constant-default columns on provider_egress_location, then
// the partial index of its mobile rows, built concurrently and so present
// only once valid and ready. The default expressions are the catalog's own
// text on PostgreSQL 18.
var providerCarrierMigrationContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return providerCarrierMigrationContractsFor(server.ProviderCarrierMigrationVersion())
})

func providerCarrierMigrationContractsFor(v server.ProviderCarrierMigrationVersions) []snMainnetMigrationContract {
	return []snMainnetMigrationContract{
		// the exit address's autonomous system and organization, and the ARIN
		// database's mobile mark, beside its class
		migrationCurrentSuffix(v.EgressColumns, "the carrier facts on provider egress locations",
			snMainnetMigrationColumns("provider_egress_location",
				snMainnetMigrationColumn{name: "egress_asn", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "egress_asn_org", kind: "character varying(256)", notNull: true, defaultExpression: "''::character varying"},
				snMainnetMigrationColumn{name: "egress_mobile", kind: "boolean", notNull: true, defaultExpression: "false"})),
		// the carrier listing's read of the mobile rows by observed time
		migrationCurrentSuffix(v.EgressMobileIndex, "the mobile provider egress locations by observed time",
			migrationFp2Index("provider_egress_location", "provider_egress_location_egress_mobile",
				"egress_class_observed_at", "egress_mobile", false)),
	}
}
