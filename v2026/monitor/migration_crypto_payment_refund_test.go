// The migration of crypto payments unlinked with a refund hash is one catalog
// contract; the faults below belong only to rolled-back disposable schemas.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The published DDL yields false before its migration and true from it,
// through the production catalog query, partial index predicates included.
func TestMigrationsCryptoPaymentRefundPublishedSchema(t *testing.T) {
	version := server.CryptoPaymentRefundSchemaMigrationVersion()
	if version < 1 || server.MigrationCount() < version {
		t.Fatal("the crypto payment refund migration is not in the list")
	}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, head := range []int{version - 1, version} {
			server.ApplyDbMigrationsUpTo(ctx, head)
			row, drift := migrationPingDatabaseCheck(t, ctx)
			if drift != "" || len(row) <= artifact.rowColumn || migrationBool(row[artifact.rowColumn]) != (head == version) {
				t.Fatalf("the crypto payment refund artifact at head %d did not follow its published schema", head)
			}
		}
	})
}

// Each column and index has an operative failure discriminator: a missing
// column, a column of another type, a refund hash index that is not unique or
// not partial, and a missing code index each page the migration's drift.
func TestMigrationsCryptoPaymentRefundSchemaFaultsReachPublicSignal(t *testing.T) {
	version := server.CryptoPaymentRefundSchemaMigrationVersion()
	faults := []struct {
		name string
		sql  string
	}{
		{name: "missing invoice refund secret", sql: `ALTER TABLE crypto_payment_intent DROP COLUMN refund_secret`},
		{name: "missing invoice refund hash", sql: `ALTER TABLE crypto_payment_intent DROP COLUMN refund_hash CASCADE`},
		{name: "text intent refund hash", sql: `ALTER TABLE solana_payment_intent ALTER COLUMN refund_hash TYPE text`},
		{name: "required intent refund secret", sql: `UPDATE solana_payment_intent SET refund_secret = '\x00' WHERE refund_secret IS NULL; ALTER TABLE solana_payment_intent ALTER COLUMN refund_secret SET NOT NULL`},
		{name: "nonunique refund hash lookup", sql: `DROP INDEX crypto_payment_intent_refund_hash; CREATE INDEX crypto_payment_intent_refund_hash ON crypto_payment_intent (refund_hash) WHERE refund_hash IS NOT NULL`},
		{name: "unfiltered refund hash lookup", sql: `DROP INDEX solana_payment_intent_refund_hash; CREATE UNIQUE INDEX solana_payment_intent_refund_hash ON solana_payment_intent (refund_hash)`},
		{name: "missing code lookup", sql: `DROP INDEX crypto_payment_intent_balance_code`},
	}
	observed := []snMainnetMigrationAlertObservation{}
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("healthy crypto payment refund schema reports drift before faults")
		}
		artifact := migrationCurrentSuffixTestContract(t, version).artifact
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatalf("observe %s: %v", fault.name, err)
				}
				observed = append(observed, snMainnetMigrationAlertObservation{alerts: alerts, want: artifact.name})
			})
		}
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatal("rolled-back crypto payment refund faults changed the healthy schema")
		}
	})
	if len(observed) != len(faults) {
		t.Fatal("not every crypto payment refund schema fault reached the public signal")
	}
	for index, observation := range observed {
		alert := requireAlertClass(t, observation.alerts, "migration-schema-drift")
		if alert.Severity != SeverityPage || alert.unobservable || !strings.Contains(alert.Observed, observation.want) {
			t.Fatalf("%s lost its owning drift verdict: %+v", faults[index].name, alert)
		}
	}
}
