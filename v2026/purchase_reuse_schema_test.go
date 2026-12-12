// The purchases' reuse slots migration (purchase_reuse_schema.go), read back
// from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the durable
// idempotency records' table, and its version is its position.
func TestPurchaseReuseMigrationIsAppended(t *testing.T) {
	version := PurchaseReuseSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("purchase reuse migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != purchaseReuseSchemaSql {
		t.Fatalf("purchase reuse migration version %d is not its position", version)
	}
	if version <= HttpIdempotencySchemaMigrationVersion() {
		t.Fatalf("purchase reuse migration %d is not after the durable idempotency records' %d", version, HttpIdempotencySchemaMigrationVersion())
	}
}

// Each of the two intent tables gains one nullable boolean column, without a
// default, and one unique partial index over the open holders of a purchase's
// slot, each only when absent, under a five-second lock bound set first. The
// indexes are built in the migration's transaction, not CONCURRENTLY, and
// nothing existing is rewritten, sampled or deleted.
func TestPurchaseReuseMigrationAddsOnlyItsSlotsAndIsBounded(t *testing.T) {
	sql := purchaseReuseSchemaSql
	for _, marker := range []string{
		`SET LOCAL lock_timeout = '5s';`,
		`ALTER TABLE gamma_payment_intent ADD COLUMN IF NOT EXISTS reusable bool NULL;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS gamma_payment_intent_reusable`,
		`ON gamma_payment_intent (network_id, hotkey, item, delivery)`,
		`ALTER TABLE crypto_payment_intent ADD COLUMN IF NOT EXISTS reusable bool NULL;`,
		`CREATE UNIQUE INDEX IF NOT EXISTS crypto_payment_intent_reusable`,
		`ON crypto_payment_intent (network_id, asset, item, delivery)`,
	} {
		if !strings.Contains(sql, marker) {
			t.Errorf("purchase reuse migration lacks %q", marker)
		}
	}
	if count := strings.Count(sql, `WHERE reusable AND credited_at IS NULL AND voided_at IS NULL;`); count != 2 {
		t.Errorf("purchase reuse migration has %d slot predicates, want one per index", count)
	}
	if strings.Count(sql, "ALTER TABLE") != 2 || strings.Count(sql, "CREATE UNIQUE INDEX") != 2 {
		t.Error("purchase reuse migration does more than add one column and one index to each intent table")
	}
	if strings.Index(sql, "lock_timeout") > strings.Index(sql, "ALTER TABLE") {
		t.Error("purchase reuse migration bounds its lock wait after it alters a table")
	}
	if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|ANALYZE|VACUUM|DELETE|TRUNCATE|DROP|CLUSTER|DEFAULT|NOT NULL|CONCURRENTLY|CREATE TABLE)\b`).MatchString(sql) {
		t.Error("purchase reuse migration touches more than its slot columns and indexes")
	}
}
