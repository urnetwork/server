// The latency split's stored share (client_reliability_latency_share_schema.go),
// read back from the migration list.
package server

import (
	"strings"
	"testing"
)

// The migration is a plain SQL migration in the list, after the one-click
// unsubscribe table's, and its version is its position.
func TestClientReliabilityLatencyShareMigrationIsAppended(t *testing.T) {
	version := ClientReliabilityLatencyShareSchemaMigrationVersion()
	if version < 1 || len(migrations) < version {
		t.Fatalf("latency share migration version %d is not in the list", version)
	}
	if sqlMigration, ok := migrations[version-1].(*SqlMigration); !ok || sqlMigration.sql != clientReliabilityLatencyShareSchemaSql {
		t.Fatalf("latency share migration version %d is not its position", version)
	}
	if version <= EmailUnsubscribeSchemaMigrationVersion() {
		t.Fatalf("latency share migration %d is not after the one-click unsubscribe table's %d", version, EmailUnsubscribeSchemaMigrationVersion())
	}
}

// One nullable column without a default, added only when absent, under a
// five-second lock bound set first: nothing is rewritten.
func TestClientReliabilityLatencyShareMigrationAddsOnlyANullableColumn(t *testing.T) {
	sql := strings.TrimSpace(clientReliabilityLatencyShareSchemaSql)
	want := "SET LOCAL lock_timeout = '5s';\n\tALTER TABLE client_reliability ADD COLUMN IF NOT EXISTS latency_share_ppb bigint NULL;"
	if sql != want {
		t.Fatalf("migration\n%s\nwant\n%s", sql, want)
	}
}
