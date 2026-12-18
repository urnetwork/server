// A release must not require the support tables. The private pending schema
// must satisfy the real monitor and detect loss of replay protection.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Exercise the catalog against a migrated private database and then remove one required index.
func TestFeedbackMigrationContractFollowsTheMarker(t *testing.T) {
	contracts := feedbackMigrationContracts()
	if !server.SidecarMgF1Linked() {
		if len(contracts) != 0 {
			t.Fatal("unlinked feedback tables affected the release monitor")
		}
		return
	}
	if len(contracts) != 1 {
		t.Fatal("missing feedback contract")
	}
	contract := migrationCurrentSuffixTestContract(t, server.CodeMigrationVersion("sidecar_mg_f1"))
	for _, table := range []string{"feedback_entry", "feedback_thread", "feedback_event", "feedback_attachment", "feedback_blob_cleanup", "feedback_coalesced_ref"} {
		if !strings.Contains(contract.query, table) {
			t.Fatalf("contract omitted %s", table)
		}
	}
	testFeedbackSchemaFault(t, contract.artifact, "DROP INDEX feedback_entry_client_ref")
}

// Observe the actual signal's artifact in the same transaction as a reversible
// fault. A gap in earlier pending migrations withholds the schema verdict, but
// cannot turn a failing feedback predicate into a passing one (SIGNALS §8.9).
type feedbackMigrationSource struct {
	snMainnetMigrationTxSource
	row Row
}

// Preserve the query result and catalog exactly as the native fixture reads them.
func (self *feedbackMigrationSource) PostgreSQL(ctx context.Context, query string) ([]Row, error) {
	rows, err := self.snMainnetMigrationTxSource.PostgreSQL(ctx, query)
	if err == nil && len(rows) == 1 && !strings.Contains(query, "FROM migration_catalog") {
		self.row = rows[0]
	}
	return rows, err
}

// Inspect healthy and faulty definitions through the production signal. On a
// qualified head only the owning artifact should page. Pending gaps must report
// unknown authority with the failed predicate counted, never a healthy schema.
func testFeedbackSchemaFault(t *testing.T, artifact migrationArtifact, fault string) {
	t.Helper()
	head := server.MigrationCount()
	known := migrationCatalogAuthorityHead(migrationCurrentSuffixContracts())
	snMainnetMigrationTestEnv().Run(t, func(tb testing.TB) {
		snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
			for failures, want := range []string{"t", "f"} {
				if failures == 1 {
					if _, err := tx.Exec(ctx, fault); err != nil {
						tb.Fatal(err)
					}
				}
				source := &feedbackMigrationSource{snMainnetMigrationTxSource: snMainnetMigrationTxSource{tx: tx}}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(source))
				if err != nil {
					tb.Fatal(err)
				}
				if artifact.rowColumn >= len(source.row) || source.row[artifact.rowColumn] != want {
					tb.Fatalf("feedback artifact at version %d did not return %q", artifact.requiredVersion, want)
				}
				if known < head {
					unknown := requireAlertClass(tb, alerts, "cannot-observe")
					expected := fmt.Sprintf("db_version=%d code_required_version=%d catalog_known_version=%d unqualified_artifact_predicates=%d", head, head, known, failures)
					if len(alerts) != 1 || unknown.Observed != expected || !unknown.unobservable || unknown.Severity != SeverityWarn {
						tb.Fatalf("expected only %q, got %s", expected, unknown.Observed)
					}
				} else if failures == 1 {
					drift := requireAlertClass(tb, alerts, "migration-schema-drift")
					if len(alerts) != 1 || drift.Severity != SeverityPage || !strings.Contains(drift.Observed, fmt.Sprintf("%s@v%d", artifact.name, artifact.requiredVersion)) {
						tb.Fatalf("missing feedback drift diagnosis: %s", drift.Observed)
					}
				} else if len(alerts) != 0 {
					tb.Fatal("qualified healthy feedback schema produced an alert")
				}
			}
		})
		row, drift := migrationPingDatabaseCheck(tb, tb.Context())
		if row[artifact.rowColumn] != "t" || drift != "" {
			tb.Fatalf("rolled-back feedback fault left drift: %s", drift)
		}
	})
}
