// The deployment signal probes the actual payment migration steps, including
// one-use constraints and the indexes used to bound recovery.
package monitor

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A release without the group must not wait for its pending tables. Each linked
// statement reports a separate contract, even when a merge moves its position.
func TestComputePaymentMigrationVersions(t *testing.T) {
	contracts := computePaymentMigrationContracts()
	if !server.SidecarMgC2Linked() {
		if len(contracts) != 0 || server.ComputePaymentMigrationVersion("compute_tee_grant") != 0 {
			t.Fatal("an unlinked binary requires pending payment tables")
		}
		return
	}
	if len(contracts) != 8 {
		t.Fatalf("got %d payment migration contracts", len(contracts))
	}
	previous := 0
	for _, contract := range contracts {
		version := contract.artifact.requiredVersion
		if version <= previous || migrationCurrentSuffixTestContract(t, version) != contract {
			t.Fatalf("payment migration %d out of order or missing", version)
		}
		previous = version
	}
}

// Execute the signal's catalog predicates on the private primary. Roll back
// each mutation independently and check that the correct step loses custody.
func TestComputePaymentMigrationDrift(t *testing.T) {
	if !server.SidecarMgC2Linked() {
		t.Skip("payment tables require sidecar_pending")
	}
	var emitted string
	source := &syntheticSource{postgresFn: func(query string) ([]Row, error) {
		if strings.Contains(query, "FROM migration_catalog") {
			return syntheticMigrationCatalogRows(server.MigrationCount()), nil
		}
		emitted = query
		return []Row{syntheticMigrationArtifactRow(server.MigrationCount())}, nil
	}}
	if _, err := NewMigrationsSignal().Run(t.Context(), syntheticSettings(source)); err != nil {
		t.Fatal(err)
	}
	_, catalog, start := strings.Cut(emitted, "index_artifact AS (")
	catalog, _, end := strings.Cut(catalog, "), constraint_artifact AS (")
	if !start || !end {
		t.Fatal("the migration signal omitted its index catalog")
	}
	snMainnetMigrationTestEnv().Run(t, func(tb testing.TB) {
		for _, fault := range []struct{ id, sql string }{
			{id: "compute_tee_grant", sql: "ALTER TABLE compute_tee_grant DROP CONSTRAINT compute_tee_grant_lookup_id_key"},
			{id: "compute_tee_grant_unused", sql: "DROP INDEX compute_tee_grant_unused"},
			{id: "compute_tee_grant_finished", sql: "DROP INDEX compute_tee_grant_finished"},
			{id: "compute_direct_usd_account", sql: "ALTER TABLE compute_direct_usd_account ALTER held_nano_usd DROP NOT NULL"},
			{id: "compute_direct_usd_request", sql: "ALTER TABLE compute_direct_usd_request DROP CONSTRAINT compute_direct_usd_request_provider_account_id_fkey"},
			{id: "compute_direct_usd_request_reflect", sql: "DROP INDEX compute_direct_usd_request_reflect"},
			{id: "compute_direct_usd_request_settle", sql: "DROP INDEX compute_direct_usd_request_settle"},
			{id: "compute_chain_stop", sql: "ALTER TABLE compute_chain_stop ALTER revision DROP NOT NULL"},
		} {
			version := server.ComputePaymentMigrationVersion(fault.id)
			contract := migrationCurrentSuffixTestContract(tb, version)
			if !strings.Contains(emitted, contract.query) {
				tb.Fatalf("signal omitted %s at %d", fault.id, version)
			}
			query := "WITH index_artifact AS (" + catalog + ") SELECT " + contract.query
			snMainnetMigrationFaultTx(tb, func(ctx context.Context, tx server.PgTx) {
				var matched bool
				if err := tx.QueryRow(ctx, query).Scan(&matched); err != nil || !matched {
					tb.Fatalf("healthy %s rejected: %v", fault.id, err)
				}
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					tb.Fatal(err)
				}
				if err := tx.QueryRow(ctx, query).Scan(&matched); err != nil || matched {
					tb.Fatalf("drift in %s missed: %v", fault.id, err)
				}
			})
		}
	})
}
