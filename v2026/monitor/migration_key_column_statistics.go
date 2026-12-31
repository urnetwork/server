// The key columns without planner statistics (server
// key_column_statistics_schema.go) belong to the migration catalog.
package monitor

import (
	"fmt"

	"github.com/urnetwork/server/v2026"
)

// Follow the migration's position after merges instead of pinning a number.
// The column's own setting is read, never its values or its statistics.
var keyColumnStatisticsMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.KeyColumnStatisticsMigrationVersion(),
		"no planner statistics for the epoch key columns",
		migrationNoColumnStatistics("verify_egress_epoch_key", "egress_key"),
		migrationNoColumnStatistics("extender_release_epoch_key", "epoch_key"))
})

// A statistics target of zero, with which ANALYZE skips the column.
func migrationNoColumnStatistics(table string, column string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid=to_regclass('public.%s')
		AND attname='%s' AND NOT attisdropped AND attstattarget=0)`, table, column)
}
