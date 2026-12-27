package server

import (
	"strings"
	"testing"
)

// Two nullable columns without a default, added only when absent, under a
// five-second lock bound set first: nothing is rewritten.
func TestGammaSecondPurchaseMigrationAddsOnlyNullableColumns(t *testing.T) {
	version := GammaSecondPurchaseSchemaMigrationVersion()
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != gammaSecondPurchaseSchemaSql {
		t.Fatalf("migration version %d is not its position", version)
	}
	if version <= PurchaseReuseSchemaMigrationVersion() {
		t.Fatalf("migration %d is not after the reuse slots' %d", version, PurchaseReuseSchemaMigrationVersion())
	}
	sql := strings.TrimSpace(gammaSecondPurchaseSchemaSql)
	if !strings.HasPrefix(sql, "SET LOCAL lock_timeout = '5s';") {
		t.Fatal("the migration does not bound its lock first")
	}
	for _, column := range []string{"beside_intent_ids uuid[]", "after_wait_expires_at timestamp"} {
		if !strings.Contains(sql, "ADD COLUMN IF NOT EXISTS "+column+" NULL") {
			t.Errorf("the migration does not add %s as a nullable column", column)
		}
	}
	for _, word := range []string{"DEFAULT", "NOT NULL", "INDEX", "UPDATE"} {
		if strings.Contains(sql, word) {
			t.Errorf("the migration holds %s", word)
		}
	}
}
