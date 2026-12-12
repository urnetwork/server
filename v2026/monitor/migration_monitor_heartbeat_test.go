// The pg-freeze write heartbeat table's contract (migration_monitor_heartbeat.go)
// against a database migrated to the head.
package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// The migrated table meets its contract; a changed column or a dropped key
// breaks it and is reported as drift.
func TestMonitorHeartbeatMigrationContractOnAMigratedDatabase(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		artifact := monitorHeartbeatMigrationContract().artifact
		name := fmt.Sprintf("%s@v%d", artifact.name, artifact.requiredVersion)
		row, drift := migrationPingDatabaseCheck(t, ctx)
		if row[artifact.rowColumn] != "t" || strings.Contains(drift, name) {
			t.Fatalf("%s reads %q on the migrated database: %s", name, row[artifact.rowColumn], drift)
		}
		for _, fault := range []struct {
			sql     string
			restore string
		}{
			{
				sql:     `ALTER TABLE monitor_heartbeat ALTER COLUMN beat_count TYPE integer`,
				restore: `ALTER TABLE monitor_heartbeat ALTER COLUMN beat_count TYPE bigint`,
			},
			{
				sql:     `ALTER TABLE monitor_heartbeat DROP CONSTRAINT monitor_heartbeat_pkey`,
				restore: `ALTER TABLE monitor_heartbeat ADD PRIMARY KEY (heartbeat_slot)`,
			},
		} {
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, fault.sql))
			})
			row, drift := migrationPingDatabaseCheck(t, ctx)
			if row[artifact.rowColumn] != "f" || !strings.Contains(drift, name) {
				t.Errorf("%s left %s reading %q, unreported: %q", fault.sql, name, row[artifact.rowColumn], drift)
			}
			server.MaintenanceTx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, fault.restore))
			})
		}
	})
}
