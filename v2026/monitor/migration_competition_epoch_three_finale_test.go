package monitor

import (
	"testing"

	"github.com/urnetwork/server/v2026"
)

func TestMigrationsCompetitionFinaleCatalog(t *testing.T) {
	roundGuard, review := server.CompetitionEpochThreeFinaleMigrationVersions()
	(&server.TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		for _, head := range []int{roundGuard - 1, roundGuard, review} {
			server.ApplyDbMigrationsUpTo(t.Context(), head)
			if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
				t.Fatalf("catalog drift at finale migration boundary %d: %s", head, drift)
			}
		}
	})
}
