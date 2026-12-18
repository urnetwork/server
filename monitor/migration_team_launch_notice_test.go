// SPDX-License-Identifier: MPL-2.0

package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// The probe is safe before publication. Afterwards each malformed preference
// must page on the Team notice contract alone.
func TestTeamLaunchNoticePublishedSchemaAndFaults(t *testing.T) {
	version := server.TeamLaunchNoticeMigrationVersion()
	artifact := migrationCurrentSuffixTestContract(t, version).artifact
	owner := fmt.Sprintf("%s@v%d", artifact.name, version)
	if artifact.rowColumn != version-589 || artifact.removedVersion != 0 {
		t.Fatalf("unexpected artifact %+v", artifact)
	}
	prefixes := map[int][]Alert{}
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		for _, head := range []int{version - 1, version} {
			server.ApplyDbMigrationsUpTo(t.Context(), head)
			source := &migrationPingDatabaseSource{}
			alerts, err := NewMigrationsSignal().Run(t.Context(), syntheticSettings(source))
			if err != nil {
				t.Fatal(err)
			}
			want := "f"
			if head == version {
				want = "t"
			}
			if got := source.artifactRow[artifact.rowColumn]; got != want {
				t.Fatalf("notice at head %d gave %q, expected %q", head, got, want)
			}
			prefixes[head] = alerts
		}
		for _, change := range []string{
			"DROP COLUMN team_launch_notice_time",
			"ALTER COLUMN team_launch_notice_time SET NOT NULL",
			"ALTER COLUMN team_launch_notice_time SET DEFAULT CURRENT_TIMESTAMP",
			"ALTER COLUMN team_launch_notice_time TYPE timestamptz",
		} {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, "ALTER TABLE account_preferences "+change); err != nil {
					t.Fatalf("applying %s: %v", change, err)
				}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatal(err)
				}
				alert := requireAlertClass(t, alerts, "migration-schema-drift")
				if alert.Severity != SeverityPage || !strings.Contains(alert.Markdown(), owner) {
					t.Fatalf("%s lost %s in %s", change, owner, alert.Markdown())
				}
			})
		}
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatalf("rolled back notice faults left %q", drift)
		}
	})
	for _, head := range []int{version - 1, version} {
		verifyCohortCensusRequireAlerts(t, "notice", head, prefixes[head], false, owner)
	}
}
