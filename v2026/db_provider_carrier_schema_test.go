// The mobile carrier filter's migrations (db_provider_carrier_schema.go), read
// back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// Both migrations are appended after the Embed grant's, the columns first,
// and each version is its position.
func TestProviderCarrierMigrationsAreAppended(t *testing.T) {
	versions := ProviderCarrierMigrationVersion()
	if versions.EgressColumns < 1 || len(migrations) < versions.EgressColumns {
		t.Fatalf("carrier columns migration version %d is not in the list", versions.EgressColumns)
	}
	if sqlMigration, ok := migrations[versions.EgressColumns-1].(*SqlMigration); !ok || sqlMigration.sql != providerCarrierEgressColumnsSql {
		t.Fatalf("carrier columns migration version %d is not its position", versions.EgressColumns)
	}
	if versions.EgressMobileIndex != versions.EgressColumns+1 || migrations[versions.EgressMobileIndex-1] != providerCarrierEgressMobileIndexMigration {
		t.Fatalf("carrier mobile index migration version %d does not follow the columns' %d", versions.EgressMobileIndex, versions.EgressColumns)
	}
	if versions.EgressColumns <= NetworkEmbedGrantSchemaMigrationVersion() {
		t.Fatalf("carrier columns migration %d is not after the Embed grant's %d", versions.EgressColumns, NetworkEmbedGrantSchemaMigrationVersion())
	}
}

// The columns are added only when absent, with constant defaults, under a
// two-second lock bound set before the ALTER; nothing is rewritten, read or
// dropped.
func TestProviderCarrierColumnsMigrationIsBoundedAndAdditive(t *testing.T) {
	sql := providerCarrierEgressColumnsSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '2s';`,
		`ALTER TABLE provider_egress_location`,
		`ADD COLUMN IF NOT EXISTS egress_asn bigint NOT NULL DEFAULT 0,`,
		`ADD COLUMN IF NOT EXISTS egress_asn_org varchar(256) NOT NULL DEFAULT '',`,
		`ADD COLUMN IF NOT EXISTS egress_mobile bool NOT NULL DEFAULT false`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("carrier columns migration lacks %q", marker)
		}
	}
	if strings.Count(sql, "ADD COLUMN") != 3 {
		t.Errorf("carrier columns migration adds %d columns, want its 3", strings.Count(sql, "ADD COLUMN"))
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("carrier columns migration bounds its lock wait after the ALTER")
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|INDEX|TYPE|USING)\b`).MatchString(sql) {
		t.Error("carrier columns migration does more than add its columns")
	}
}

// The index is built online, after a recovery drop of an interrupted build,
// and the schema audit replays the same definition in a transaction.
func TestProviderCarrierMobileIndexIsBuiltOnline(t *testing.T) {
	migration := providerCarrierEgressMobileIndexMigration
	steps := migration.productionSqlSteps()
	if len(steps) != 2 || !strings.HasPrefix(steps[0], "DROP INDEX CONCURRENTLY IF EXISTS provider_egress_location_egress_mobile") {
		t.Fatalf("the mobile index's first step is not its recovery drop: %q", steps)
	}
	definition := regexp.MustCompile(`\s+`).ReplaceAllString(steps[1], " ")
	if definition != "CREATE INDEX CONCURRENTLY provider_egress_location_egress_mobile ON provider_egress_location (egress_class_observed_at) WHERE egress_mobile" {
		t.Fatalf("the mobile index is %q", definition)
	}
	audit := regexp.MustCompile(`\s+`).ReplaceAllString(migration.auditSql, " ")
	if !strings.Contains(audit, "CREATE INDEX provider_egress_location_egress_mobile ON provider_egress_location (egress_class_observed_at) WHERE egress_mobile") || strings.Contains(audit, "CONCURRENTLY") {
		t.Fatalf("the mobile index's audit form is %q", audit)
	}
}
