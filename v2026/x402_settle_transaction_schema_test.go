// The x402 renewals' unique settle transaction index
// (x402_settle_transaction_schema.go), read back from the migration list.
package server

import (
	"regexp"
	"strings"
	"testing"
)

// The migration is an online migration in the list, after the address a
// password reset code was sent to, and its version is its position.
func TestX402SettleTransactionIndexMigrationIsAppended(t *testing.T) {
	version := X402SettleTransactionIndexMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("x402 settle transaction index migration version %d is not in the list", version)
	}
	if online, ok := migrations[version-1].(*OnlineSqlMigration); !ok || online != x402SettleTransactionIndexMigration {
		t.Fatalf("x402 settle transaction index migration version %d is not its position", version)
	}
	if version <= UserAuthResetAddressSchemaMigrationVersion() {
		t.Fatalf("x402 settle transaction index migration %d is not after the reset code address's %d", version, UserAuthResetAddressSchemaMigrationVersion())
	}
}

// One unique partial index of the x402 renewals by their settle transaction,
// built concurrently after its leftover is dropped, and the same index in the
// audit's form; nothing else is created, written or dropped.
func TestX402SettleTransactionIndexMigrationBuildsOnlyItsIndex(t *testing.T) {
	migration := x402SettleTransactionIndexMigration
	steps := migration.productionSqlSteps()
	if len(steps) != 2 {
		t.Fatalf("x402 settle transaction index migration has %d steps, want the recovery and the build", len(steps))
	}
	oneLine := func(sql string) string {
		return strings.Join(strings.Fields(sql), " ")
	}
	if oneLine(steps[0]) != "DROP INDEX CONCURRENTLY IF EXISTS subscription_renewal_x402_transaction" {
		t.Errorf("recovery step = %q", oneLine(steps[0]))
	}
	want := "CREATE UNIQUE INDEX CONCURRENTLY subscription_renewal_x402_transaction ON subscription_renewal (transaction_id) WHERE market = 'x402' AND transaction_id <> ''"
	if oneLine(steps[1]) != want {
		t.Errorf("build step = %q, want %q", oneLine(steps[1]), want)
	}
	audit := oneLine(migration.auditSql)
	wantAudit := "DROP INDEX IF EXISTS subscription_renewal_x402_transaction; CREATE UNIQUE INDEX subscription_renewal_x402_transaction ON subscription_renewal (transaction_id) WHERE market = 'x402' AND transaction_id <> ''"
	if audit != wantAudit {
		t.Errorf("audit = %q, want %q", audit, wantAudit)
	}
	for _, sql := range []string{steps[0], steps[1], migration.auditSql} {
		if regexp.MustCompile(`(?i)\b(UPDATE|INSERT|DELETE|TRUNCATE|ALTER|CREATE TABLE|ANALYZE|VACUUM|CLUSTER)\b`).MatchString(sql) {
			t.Errorf("x402 settle transaction index migration does more than build its index: %q", oneLine(sql))
		}
	}
}
