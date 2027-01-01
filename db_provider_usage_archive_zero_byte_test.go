package server

import (
	"strings"
	"testing"
)

// Pure: the migration that skips zero-byte snapshots replaces only the
// capture's body, under its name, and locks or rewrites no table; the
// archive's schema migration still publishes the original body, byte for
// byte.
func TestProviderUsageArchiveZeroByteSkipMigrationShape(t *testing.T) {
	version := ProviderUsageArchiveZeroByteSkipMigrationVersion()
	if !(0 < version && version <= MigrationCount()) {
		t.Fatalf("the zero-byte skip migration is at version %d of %d", version, MigrationCount())
	}
	sql := strings.TrimSpace(providerUsageArchiveZeroByteSkipSql)
	if !strings.HasPrefix(sql, "CREATE OR REPLACE FUNCTION transfer_contract_usage_archive_capture()") {
		t.Fatal("the migration does not replace the capture under its name")
	}
	if strings.Count(sql, ProviderUsageArchiveCaptureZeroByteFunctionBodySql) != 1 {
		t.Fatal("the migration does not install the published body")
	}
	for _, statement := range []string{"DROP ", "ALTER TABLE", "CREATE TRIGGER", "LOCK ", "UPDATE ", "TRUNCATE"} {
		if strings.Contains(sql, statement) {
			t.Fatalf("the migration runs %q", statement)
		}
	}
	if strings.Count(providerUsageArchiveSchemaSql, ProviderUsageArchiveCaptureOriginalFunctionBodySql) != 1 ||
		strings.Contains(providerUsageArchiveSchemaSql, "provider_work_reservation_original") {
		t.Fatal("the archive's schema migration no longer publishes the original capture")
	}
	if version <= migrationVersionOf(providerUsageArchiveSchemaSql) {
		t.Fatal("the zero-byte skip migration does not follow the archive's schema migration")
	}
}
